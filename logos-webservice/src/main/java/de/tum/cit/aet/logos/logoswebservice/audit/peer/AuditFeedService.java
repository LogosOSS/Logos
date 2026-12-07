package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.sql.Timestamp;
import java.util.List;
import java.util.UUID;

import org.springframework.jdbc.core.namedparam.MapSqlParameterSource;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.stereotype.Service;

import de.tum.cit.aet.logos.logoswebservice.audit.DeploymentOutcomes;

/**
 * Reads the deployments of this environment for another environment. The order is the order of change, not of start:
 * a plan that is still running moves to the end each time a step reports. A page is read to one entry more than its
 * size, and the extra entry tells whether another page follows.
 */
@Service
public class AuditFeedService {

    private static final String SQL = """
        SELECT p.id, p.number, p.tag, p.status, p.initiator, p.abandoned_by, p.created_at, p.finished_at,
               p.last_activity_at, %s
        FROM deployment_plans p
        %s
        WHERE (CAST(:since AS timestamptz) IS NULL OR p.last_activity_at >= :since)
          AND (CAST(:cursorTime AS timestamptz) IS NULL
               OR (p.last_activity_at, p.id) > (CAST(:cursorTime AS timestamptz), CAST(:cursorId AS uuid)))
        ORDER BY p.last_activity_at ASC, p.id ASC
        LIMIT :limit
        """.formatted(DeploymentOutcomes.COLUMNS, DeploymentOutcomes.JOIN);

    private final NamedParameterJdbcTemplate jdbc;

    public AuditFeedService(NamedParameterJdbcTemplate jdbc) {
        this.jdbc = jdbc;
    }

    /**
     * @param since  the earliest last activity to list, or null for all
     * @param cursor where the previous page ended, or null for the first page
     */
    public AuditFeed.Page list(java.time.Instant since, AuditFeed.Cursor cursor, int limit) {
        List<AuditFeed.Deployment> rows = jdbc.query(SQL, new MapSqlParameterSource()
                .addValue("since", since == null ? null : Timestamp.from(since))
                .addValue("cursorTime", cursor == null ? null : Timestamp.from(cursor.at()))
                .addValue("cursorId", cursor == null ? null : cursor.id().toString())
                .addValue("limit", limit + 1),
            (rs, row) -> {
                DeploymentOutcomes.Outcome outcome = DeploymentOutcomes.Outcome.read(rs);
                Timestamp finished = rs.getTimestamp("finished_at");
                return new AuditFeed.Deployment(
                    rs.getObject("id", UUID.class),
                    rs.getLong("number"),
                    rs.getString("tag"),
                    rs.getString("status"),
                    rs.getString("initiator"),
                    rs.getString("abandoned_by"),
                    outcome.failure(),
                    outcome.failedDeployer(),
                    outcome.message(),
                    rs.getTimestamp("created_at").toInstant(),
                    finished == null ? null : finished.toInstant(),
                    rs.getTimestamp("last_activity_at").toInstant());
            });
        boolean more = rows.size() > limit;
        List<AuditFeed.Deployment> page = more ? rows.subList(0, limit) : rows;
        String next = more ? new AuditFeed.Cursor(page.getLast().lastActivityAt(), page.getLast().id()).encode() : null;
        return new AuditFeed.Page(page, next);
    }
}
