package de.tum.cit.aet.logos.logoswebservice.audit;

import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Timestamp;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;
import java.util.UUID;

import org.springframework.jdbc.core.namedparam.MapSqlParameterSource;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.stereotype.Service;

import de.tum.cit.aet.logos.logoswebservice.deployments.service.ImageTags;

/**
 * Reads the Audit Log: the permission changes and the deployments that changed something, in one list, newest first.
 *
 * <p>The two kinds live in tables of their own. Each is read to one entry more than a page, in the order of the log,
 * and the two are merged, so a page costs two short queries. The extra entry tells whether another page follows.
 */
@Service
public class AuditEventService {

    private static final int PERMISSION_RANK = 0;
    private static final int DEPLOYMENT_RANK = 1;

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

    /** Only the deployments that changed something (see {@link DeploymentChanges}), so a page is full of them. */
    private static final String DEPLOYMENT_SQL = """
        SELECT p.id, p.number, p.tag, p.status, p.initiator, p.initiator_user_id, p.abandoned_by,
               p.created_at, p.finished_at, %s
        FROM deployment_plans p
        %s
        WHERE %s
          AND (CAST(:fromTime AS timestamptz) IS NULL OR p.created_at >= :fromTime)
          AND (CAST(:toTime AS timestamptz) IS NULL OR p.created_at < :toTime)
          AND (CAST(:cursorTime AS timestamptz) IS NULL OR p.created_at < :cursorTime
               OR (p.created_at = :cursorTime AND p.number < :tieBound))
        ORDER BY p.created_at DESC, p.number DESC
        LIMIT :limit
        """.formatted(DeploymentOutcomes.COLUMNS, DeploymentOutcomes.JOIN, DeploymentChanges.CONDITION);

    private final NamedParameterJdbcTemplate jdbc;

    public AuditEventService(NamedParameterJdbcTemplate jdbc) {
        this.jdbc = jdbc;
    }

    /**
     * What to list. A filter on a team, key, model or provider names permissions, so it leaves out the deployments,
     * which have none of them.
     *
     * @param type   {@link AuditEvents#PERMISSION} or {@link AuditEvents#DEPLOYMENT} for one kind, or null for both
     * @param cursor where the previous page ended, or null for the first page
     */
    public record Query(
        String type,
        Integer teamId,
        Integer apiKeyId,
        Integer modelId,
        Integer providerId,
        Instant from,
        Instant to,
        AuditCursor cursor,
        int limit
    ) {

        boolean includesPermissions() {
            return type == null || AuditEvents.PERMISSION.equals(type);
        }

        boolean includesDeployments() {
            boolean permissionFilter = teamId != null || apiKeyId != null || modelId != null || providerId != null;
            return (type == null || AuditEvents.DEPLOYMENT.equals(type)) && !permissionFilter;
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
        rows.sort(NEWEST_FIRST);

        boolean more = rows.size() > query.limit();
        List<Row> page = more ? rows.subList(0, query.limit()) : rows;
        String next = more ? cursorOf(page.getLast()).encode() : null;
        return new AuditEvents.Page(page.stream().map(Row::event).toList(), next);
    }

    private List<Row> permissionChanges(Query query) {
        return jdbc.query(PERMISSION_SQL, parameters(query, PERMISSION_RANK).addValue("teamId", query.teamId())
                .addValue("keyId", query.apiKeyId()).addValue("modelId", query.modelId())
                .addValue("providerId", query.providerId()),
            (rs, row) -> permissionRow(rs));
    }

    private List<Row> deployments(Query query) {
        return jdbc.query(DEPLOYMENT_SQL, parameters(query, DEPLOYMENT_RANK), (rs, row) -> deploymentRow(rs));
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
        return new Row(at, PERMISSION_RANK, id, new AuditEvents.Event(AuditEvents.PERMISSION, at, actor, change, null));
    }

    private static Row deploymentRow(ResultSet rs) throws SQLException {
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
            outcome.failure(),
            outcome.failedDeployer(),
            outcome.message(),
            rs.getString("abandoned_by"),
            finished == null ? null : finished.toInstant());
        return new Row(at, DEPLOYMENT_RANK, number,
            new AuditEvents.Event(AuditEvents.DEPLOYMENT, at, actor, null, deployment));
    }

    private static AuditEvents.Build build(String tag) {
        ImageTags.Build build = ImageTags.build(tag);
        return new AuditEvents.Build(build.kind(), build.pullRequest());
    }
}
