package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.sql.Timestamp;
import java.time.Instant;
import java.util.List;
import java.util.Optional;

import org.springframework.jdbc.core.namedparam.MapSqlParameterSource;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.jdbc.core.namedparam.SqlParameterSource;
import org.springframework.stereotype.Component;
import org.springframework.transaction.annotation.Transactional;

/**
 * The copy of the deployments of other environments, and how far each of them was read.
 *
 * <p>What a deployment records at its start (number, tag, initiator, time) is written once; a later read of the same
 * deployment cannot change it. The outcome follows the other environment, because it can change there after the plan
 * was closed: a deployer that reports late turns a plan that timed out into one that succeeded. An answer that is older
 * than the copy, by the time of the last change there, does not change it: two copies of the web service can read one
 * environment at the same time and save their answers in the wrong order.
 */
@Component
public class PeerDeploymentStore {

    private static final String UPSERT = """
        INSERT INTO peer_deployments (peer, remote_id, number, tag, status, initiator, abandoned_by, failure,
                                      failed_deployer, failure_message, created_at, finished_at, last_activity_at)
        VALUES (:peer, :remoteId, :number, :tag, :status, :initiator, :abandonedBy, :failure,
                :failedDeployer, :failureMessage, :createdAt, :finishedAt, :lastActivityAt)
        ON CONFLICT (peer, remote_id) DO UPDATE SET
            status = EXCLUDED.status,
            abandoned_by = EXCLUDED.abandoned_by,
            failure = EXCLUDED.failure,
            failed_deployer = EXCLUDED.failed_deployer,
            failure_message = EXCLUDED.failure_message,
            finished_at = EXCLUDED.finished_at,
            last_activity_at = EXCLUDED.last_activity_at
        WHERE peer_deployments.last_activity_at IS NULL
           OR peer_deployments.last_activity_at <= EXCLUDED.last_activity_at
        """;

    /** The watermark only moves forward, also if two copies of the webservice read the same environment at once. */
    private static final String ADVANCE = """
        INSERT INTO peer_sync_state (peer, watermark)
        VALUES (:peer, :watermark)
        ON CONFLICT (peer) DO UPDATE SET
            watermark = GREATEST(COALESCE(peer_sync_state.watermark, EXCLUDED.watermark), EXCLUDED.watermark)
        """;

    private static final String SUCCESS = """
        INSERT INTO peer_sync_state (peer, last_attempt_at, last_success_at, last_error)
        VALUES (:peer, :at, :at, NULL)
        ON CONFLICT (peer) DO UPDATE SET last_attempt_at = :at, last_success_at = :at, last_error = NULL
        """;

    private static final String FAILURE = """
        INSERT INTO peer_sync_state (peer, last_attempt_at, last_error)
        VALUES (:peer, :at, :error)
        ON CONFLICT (peer) DO UPDATE SET last_attempt_at = :at, last_error = :error
        """;

    /**
     * How an environment was read the last time.
     *
     * @param watermark     the newest activity of the other environment that is in the copy
     * @param lastAttemptAt when the last read started
     * @param lastSuccessAt when a read last ended without an error
     * @param lastError     why the last read failed, or null if it went through
     */
    public record SyncState(String peer, Instant watermark, Instant lastAttemptAt, Instant lastSuccessAt, String lastError) {
    }

    private final NamedParameterJdbcTemplate jdbc;

    public PeerDeploymentStore(NamedParameterJdbcTemplate jdbc) {
        this.jdbc = jdbc;
    }

    public Optional<Instant> watermark(String peer) {
        List<Timestamp> found = jdbc.query("SELECT watermark FROM peer_sync_state WHERE peer = :peer",
            new MapSqlParameterSource("peer", peer), (rs, row) -> rs.getTimestamp("watermark"));
        return found.stream().filter(time -> time != null).findFirst().map(Timestamp::toInstant);
    }

    /**
     * Keeps a page of deployments and moves the watermark to {@code watermark}, in one transaction: the next read
     * never starts after a deployment that was not kept.
     *
     * @param watermark the newest activity in the page, or null if the page kept nothing
     */
    @Transactional
    public void save(String peer, List<PeerDeployment> deployments, Instant watermark) {
        if (!deployments.isEmpty()) {
            SqlParameterSource[] rows = deployments.stream().map(deployment -> row(peer, deployment))
                .toArray(SqlParameterSource[]::new);
            jdbc.batchUpdate(UPSERT, rows);
        }
        if (watermark != null) {
            jdbc.update(ADVANCE, new MapSqlParameterSource().addValue("peer", peer)
                .addValue("watermark", Timestamp.from(watermark)));
        }
    }

    public void recordSuccess(String peer, Instant at) {
        jdbc.update(SUCCESS, new MapSqlParameterSource().addValue("peer", peer).addValue("at", Timestamp.from(at)));
    }

    /** @param error a short text for the Audit Log; it must hold no secret */
    public void recordFailure(String peer, Instant at, String error) {
        jdbc.update(FAILURE, new MapSqlParameterSource().addValue("peer", peer).addValue("at", Timestamp.from(at))
            .addValue("error", error.length() <= 200 ? error : error.substring(0, 200)));
    }

    /** Every environment that was read, also one that was taken out of the settings since. */
    public List<SyncState> states() {
        return jdbc.query("""
            SELECT peer, watermark, last_attempt_at, last_success_at, last_error
            FROM peer_sync_state
            ORDER BY peer
            """, (rs, row) -> new SyncState(
                rs.getString("peer"),
                instant(rs.getTimestamp("watermark")),
                instant(rs.getTimestamp("last_attempt_at")),
                instant(rs.getTimestamp("last_success_at")),
                rs.getString("last_error")));
    }

    private static SqlParameterSource row(String peer, PeerDeployment deployment) {
        return new MapSqlParameterSource()
            .addValue("peer", peer)
            .addValue("remoteId", deployment.remoteId())
            .addValue("number", deployment.number())
            .addValue("tag", deployment.tag())
            .addValue("status", deployment.status())
            .addValue("initiator", deployment.initiator())
            .addValue("abandonedBy", deployment.abandonedBy())
            .addValue("failure", deployment.failure())
            .addValue("failedDeployer", deployment.failedDeployer())
            .addValue("failureMessage", deployment.failureMessage())
            .addValue("createdAt", Timestamp.from(deployment.createdAt()))
            .addValue("finishedAt", deployment.finishedAt() == null ? null : Timestamp.from(deployment.finishedAt()))
            .addValue("lastActivityAt", Timestamp.from(deployment.lastActivityAt()));
    }

    private static Instant instant(Timestamp time) {
        return time == null ? null : time.toInstant();
    }
}
