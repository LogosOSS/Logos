package de.tum.cit.aet.logos.logoswebservice.audit;

import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Timestamp;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;
import java.util.function.Function;
import java.util.stream.Collectors;

import org.springframework.jdbc.core.namedparam.MapSqlParameterSource;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.stereotype.Service;

import de.tum.cit.aet.logos.logoswebservice.audit.peer.AuditPeers;
import de.tum.cit.aet.logos.logoswebservice.audit.peer.PeerDeploymentStore;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.ImageTags;

/**
 * Reads the Audit Log: the permission changes, the deployments of this environment and the copies of the deployments of
 * other environments in one list, newest first.
 *
 * <p>The three kinds live in tables of their own. Each is read to one entry more than a page, in the order of the log,
 * and the three are merged, so a page costs three short queries. The extra entry tells whether another page follows.
 */
@Service
public class AuditEventService {

    private static final int PERMISSION_RANK = 0;
    private static final int DEPLOYMENT_RANK = 1;
    private static final int PEER_DEPLOYMENT_RANK = 2;

    /** The order of the log: the newest first, and at the same time the kinds in the order of their rank, the higher id first. */
    private static final Comparator<Row> NEWEST_FIRST = Comparator.comparing(Row::at).reversed()
        .thenComparingInt(Row::rank)
        .thenComparing(Comparator.comparingLong(Row::id).reversed());

    /** Names the user of a permission change as the rest of the application does: first and last name, else user name. */
    private static final String PERMISSION_SQL = """
        SELECT a.id, a.occurred_at, a.actor_user_id, a.actor_role,
               COALESCE(NULLIF(btrim(concat_ws(' ', u.prename, u.name)), ''), u.username) AS actor_name,
               a.team_id, a.team_name, a.api_key_id, a.scope_type, a.scope_id, a.scope_name,
               a.target_type, a.target_id, a.target_name, a.action, a.cause
        FROM permission_audit_log a
        LEFT JOIN users u ON u.id = a.actor_user_id
        WHERE (CAST(:teamId AS integer) IS NULL OR a.team_id = :teamId)
          AND (CAST(:keyId AS integer) IS NULL OR a.api_key_id = :keyId)
          AND (CAST(:modelId AS integer) IS NULL OR (a.target_type = 'model' AND a.target_id = :modelId))
          AND (CAST(:providerId AS integer) IS NULL OR (a.target_type = 'provider' AND a.target_id = :providerId))
          AND (CAST(:fromTime AS timestamptz) IS NULL OR a.occurred_at >= :fromTime)
          AND (CAST(:toTime AS timestamptz) IS NULL OR a.occurred_at < :toTime)
          AND (CAST(:cursorTime AS timestamptz) IS NULL OR a.occurred_at < :cursorTime
               OR (a.occurred_at = :cursorTime AND a.id < :tieBound))
        ORDER BY a.occurred_at DESC, a.id DESC
        LIMIT :limit
        """;

    private static final String DEPLOYMENT_SQL = """
        SELECT p.id, p.number, p.tag, p.status, p.environment, p.initiator, p.initiator_user_id, p.abandoned_by,
               p.created_at, p.finished_at, %s
        FROM deployment_plans p
        %s
        WHERE (CAST(:fromTime AS timestamptz) IS NULL OR p.created_at >= :fromTime)
          AND (CAST(:toTime AS timestamptz) IS NULL OR p.created_at < :toTime)
          AND (CAST(:cursorTime AS timestamptz) IS NULL OR p.created_at < :cursorTime
               OR (p.created_at = :cursorTime AND p.number < :tieBound))
        ORDER BY p.created_at DESC, p.number DESC
        LIMIT :limit
        """.formatted(DeploymentOutcomes.COLUMNS, DeploymentOutcomes.JOIN);

    private static final String PEER_DEPLOYMENT_SQL = """
        SELECT d.id, d.peer, d.remote_id, d.number, d.tag, d.status, d.initiator, d.abandoned_by, d.failure,
               d.failed_deployer, d.failure_message, d.created_at, d.finished_at
        FROM peer_deployments d
        WHERE (CAST(:source AS varchar) IS NULL OR d.peer = :source)
          AND (CAST(:fromTime AS timestamptz) IS NULL OR d.created_at >= :fromTime)
          AND (CAST(:toTime AS timestamptz) IS NULL OR d.created_at < :toTime)
          AND (CAST(:cursorTime AS timestamptz) IS NULL OR d.created_at < :cursorTime
               OR (d.created_at = :cursorTime AND d.id < :tieBound))
        ORDER BY d.created_at DESC, d.id DESC
        LIMIT :limit
        """;

    private final NamedParameterJdbcTemplate jdbc;
    private final AuditPeers peers;
    private final PeerDeploymentStore peerStore;

    public AuditEventService(NamedParameterJdbcTemplate jdbc, AuditPeers peers, PeerDeploymentStore peerStore) {
        this.jdbc = jdbc;
        this.peers = peers;
        this.peerStore = peerStore;
    }

    /**
     * What to list. A filter on a team, key, model or provider names permissions, so it leaves out the deployments,
     * which have none of them.
     *
     * @param type   {@link AuditEvents#PERMISSION} or {@link AuditEvents#DEPLOYMENT} for one kind, or null for both
     * @param source {@link AuditEvents#LOCAL} for what happened in this environment, the host name of another
     *               environment for the copy of its deployments, or null for all. Another environment has no
     *               permission changes in the log.
     * @param cursor where the previous page ended, or null for the first page
     */
    public record Query(
        String type,
        Integer teamId,
        Integer apiKeyId,
        Integer modelId,
        Integer providerId,
        String source,
        Instant from,
        Instant to,
        AuditCursor cursor,
        int limit
    ) {

        boolean includesPermissions() {
            return (type == null || AuditEvents.PERMISSION.equals(type)) && fromThisEnvironment();
        }

        boolean includesDeployments() {
            return deploymentsWanted() && fromThisEnvironment();
        }

        boolean includesPeerDeployments() {
            return deploymentsWanted() && !AuditEvents.LOCAL.equals(source);
        }

        private boolean deploymentsWanted() {
            boolean permissionFilter = teamId != null || apiKeyId != null || modelId != null || providerId != null;
            return (type == null || AuditEvents.DEPLOYMENT.equals(type)) && !permissionFilter;
        }

        private boolean fromThisEnvironment() {
            return source == null || AuditEvents.LOCAL.equals(source);
        }
    }

    /** An entry with the position that orders it. */
    private record Row(Instant at, int rank, long id, AuditEvents.Event event) {
    }

    public AuditEvents.Page list(Query query) {
        List<Row> rows = new ArrayList<>();
        if (query.includesPermissions()) {
            rows.addAll(permissionChanges(query));
        }
        if (query.includesDeployments()) {
            rows.addAll(deployments(query));
        }
        if (query.includesPeerDeployments()) {
            rows.addAll(peerDeployments(query));
        }
        rows.sort(NEWEST_FIRST);

        boolean more = rows.size() > query.limit();
        List<Row> page = more ? rows.subList(0, query.limit()) : rows;
        String next = more ? cursorOf(page.getLast()).encode() : null;
        return new AuditEvents.Page(page.stream().map(Row::event).toList(), next);
    }

    /**
     * The name of this environment and the other environments of the log, with how the last read of each went. It lists
     * the ones that are set and the ones that were set once and have copies in the log.
     */
    public AuditEvents.Sources sources() {
        Map<String, PeerDeploymentStore.SyncState> states = peerStore.states().stream()
            .collect(Collectors.toMap(PeerDeploymentStore.SyncState::peer, Function.identity()));
        Set<String> configured = new HashSet<>();
        List<AuditEvents.PeerSource> sources = new ArrayList<>();
        for (AuditPeers.Peer peer : peers.peers()) {
            configured.add(peer.label());
            sources.add(source(peer.label(), peer.name(), true, states.get(peer.label())));
        }
        states.forEach((label, state) -> {
            if (!configured.contains(label)) {
                sources.add(source(label, null, false, state));
            }
        });
        sources.sort(Comparator.comparing(AuditEvents.PeerSource::id));
        return new AuditEvents.Sources(peers.name(), sources);
    }

    private static AuditEvents.PeerSource source(String id, String name, boolean configured,
            PeerDeploymentStore.SyncState state) {
        return state == null
            ? new AuditEvents.PeerSource(id, name, configured, null, null, null)
            : new AuditEvents.PeerSource(id, name, configured, state.lastAttemptAt(), state.lastSuccessAt(),
                state.lastError());
    }

    private List<Row> permissionChanges(Query query) {
        return jdbc.query(PERMISSION_SQL, parameters(query, PERMISSION_RANK).addValue("teamId", query.teamId())
                .addValue("keyId", query.apiKeyId()).addValue("modelId", query.modelId())
                .addValue("providerId", query.providerId()),
            (rs, row) -> permissionRow(rs));
    }

    private List<Row> deployments(Query query) {
        String name = peers.name();
        return jdbc.query(DEPLOYMENT_SQL, parameters(query, DEPLOYMENT_RANK), (rs, row) -> deploymentRow(rs, name));
    }

    private List<Row> peerDeployments(Query query) {
        return jdbc.query(PEER_DEPLOYMENT_SQL, parameters(query, PEER_DEPLOYMENT_RANK).addValue("source", query.source()),
            (rs, row) -> peerDeploymentRow(rs));
    }

    /** The parameters that every kind has: the time range, the cursor and the size of the read. */
    private static MapSqlParameterSource parameters(Query query, int rank) {
        AuditCursor cursor = query.cursor();
        return new MapSqlParameterSource()
            .addValue("fromTime", query.from() == null ? null : Timestamp.from(query.from()))
            .addValue("toTime", query.to() == null ? null : Timestamp.from(query.to()))
            .addValue("cursorTime", cursor == null ? null : Timestamp.from(cursor.at()))
            .addValue("tieBound", cursor == null ? 0L : tieBound(cursor, rank))
            .addValue("limit", query.limit() + 1);
    }

    /**
     * Which entries of the same time as the cursor follow it. Entries of a kind that goes after the kind of the cursor
     * all follow, entries of the same kind follow with a smaller id, and entries of a kind that goes before do not.
     */
    private static long tieBound(AuditCursor cursor, int rank) {
        if (rank > cursor.rank()) {
            return Long.MAX_VALUE;
        }
        return rank == cursor.rank() ? cursor.id() : Long.MIN_VALUE;
    }

    private static AuditCursor cursorOf(Row row) {
        return new AuditCursor(row.at(), row.rank(), row.id());
    }

    private static Row permissionRow(ResultSet rs) throws SQLException {
        Instant at = rs.getTimestamp("occurred_at").toInstant();
        long id = rs.getLong("id");
        AuditEvents.Actor actor = new AuditEvents.Actor(
            rs.getObject("actor_user_id", Integer.class), rs.getString("actor_name"), rs.getString("actor_role"));
        AuditEvents.PermissionChange change = new AuditEvents.PermissionChange(
            id,
            rs.getObject("team_id", Integer.class),
            rs.getString("team_name"),
            rs.getObject("api_key_id", Integer.class),
            rs.getString("scope_type"),
            rs.getInt("scope_id"),
            rs.getString("scope_name"),
            rs.getString("target_type"),
            rs.getInt("target_id"),
            rs.getString("target_name"),
            rs.getString("action"),
            rs.getString("cause"));
        return new Row(at, PERMISSION_RANK, id,
            new AuditEvents.Event(AuditEvents.PERMISSION, at, AuditEvents.LOCAL, actor, change, null));
    }

    /** A deployment of this environment shows the host it recorded and the name that this environment has now. */
    private static Row deploymentRow(ResultSet rs, String environmentName) throws SQLException {
        Instant at = rs.getTimestamp("created_at").toInstant();
        long number = rs.getLong("number");
        String tag = rs.getString("tag");
        Timestamp finished = rs.getTimestamp("finished_at");
        DeploymentOutcomes.Outcome outcome = DeploymentOutcomes.Outcome.read(rs);
        AuditEvents.Actor actor = new AuditEvents.Actor(
            rs.getObject("initiator_user_id", Integer.class), rs.getString("initiator"), null);
        AuditEvents.Deployment deployment = new AuditEvents.Deployment(
            rs.getObject("id", UUID.class),
            number,
            tag,
            ImageTags.commitHash(tag).orElse(null),
            build(tag),
            rs.getString("status"),
            rs.getString("environment"),
            environmentName,
            outcome.failure(),
            outcome.failedDeployer(),
            outcome.message(),
            rs.getString("abandoned_by"),
            finished == null ? null : finished.toInstant(),
            null);
        return new Row(at, DEPLOYMENT_RANK, number,
            new AuditEvents.Event(AuditEvents.DEPLOYMENT, at, AuditEvents.LOCAL, actor, null, deployment));
    }

    /**
     * A copy shows the host name of the other environment and the name that the settings of this one give it, and links
     * to the page of the deployment there. An environment that the settings no longer name has no name and no link.
     */
    private Row peerDeploymentRow(ResultSet rs) throws SQLException {
        Instant at = rs.getTimestamp("created_at").toInstant();
        long id = rs.getLong("id");
        String peer = rs.getString("peer");
        String tag = rs.getString("tag");
        UUID remoteId = rs.getObject("remote_id", UUID.class);
        Timestamp finished = rs.getTimestamp("finished_at");
        Optional<AuditPeers.Peer> configured = peers.find(peer);
        AuditEvents.Actor actor = new AuditEvents.Actor(null, rs.getString("initiator"), null);
        AuditEvents.Deployment deployment = new AuditEvents.Deployment(
            remoteId,
            rs.getLong("number"),
            tag,
            ImageTags.commitHash(tag).orElse(null),
            build(tag),
            rs.getString("status"),
            peer,
            configured.map(AuditPeers.Peer::name).orElse(null),
            rs.getString("failure"),
            rs.getString("failed_deployer"),
            rs.getString("failure_message"),
            rs.getString("abandoned_by"),
            finished == null ? null : finished.toInstant(),
            configured.map(found -> found.origin() + "/deployments/" + remoteId).orElse(null));
        return new Row(at, PEER_DEPLOYMENT_RANK, id,
            new AuditEvents.Event(AuditEvents.DEPLOYMENT, at, peer, actor, null, deployment));
    }

    private static AuditEvents.Build build(String tag) {
        ImageTags.Build build = ImageTags.build(tag);
        return new AuditEvents.Build(build.kind(), build.pullRequest());
    }
}
