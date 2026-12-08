package de.tum.cit.aet.logos.logoswebservice.audit;

import java.sql.Timestamp;
import java.time.Instant;
import java.util.UUID;

import org.springframework.jdbc.core.JdbcTemplate;

/**
 * Rows of the deployment tables, with fixed times, for the tests of the Audit Log. They go straight into the tables, so
 * that the order, the pages and the filters are exact.
 */
public final class AuditFixtures {

    public static final String SHA = "b15c83c4bfde4bc9188e32afdb1b706e56f526e0";

    private AuditFixtures() {
    }

    /** A deployment that started at {@code at} and last changed then. At most one may be running. */
    public static UUID plan(JdbcTemplate jdbc, long number, String tag, String status, String initiator, Integer initiatorId,
                     Instant at, Instant finishedAt) {
        UUID id = UUID.randomUUID();
        jdbc.update("""
            INSERT INTO deployment_plans (id, number, tag, status, initiator, initiator_user_id, created_at, finished_at,
                last_activity_at)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)""",
            id, number, tag, status, initiator, initiatorId, Timestamp.from(at),
            finishedAt == null ? null : Timestamp.from(finishedAt), Timestamp.from(at));
        return id;
    }

    /** A step of a plan, at its position. The first step is the core, the others are workers. */
    public static void step(JdbcTemplate jdbc, UUID plan, int position, String deployer, String status, String failure,
                     String message) {
        jdbc.update("""
            INSERT INTO deployment_steps (id, plan_id, position, kind, deployer_name, status, failure, message)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?)""",
            UUID.randomUUID(), plan, position, position == 0 ? "core" : "worker", deployer, status, failure, message);
    }

    /** An admin abandoned the plan. */
    public static void abandon(JdbcTemplate jdbc, UUID plan, String who) {
        jdbc.update("UPDATE deployment_plans SET abandoned_by = ? WHERE id = ?", who, plan);
    }

    public static void clearDeployments(JdbcTemplate jdbc) {
        jdbc.update("DELETE FROM deployment_steps");
        jdbc.update("DELETE FROM deployment_plans");
    }
}
