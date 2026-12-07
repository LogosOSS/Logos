package de.tum.cit.aet.logos.logoswebservice.audit;

import java.sql.ResultSet;
import java.sql.SQLException;

import de.tum.cit.aet.logos.logoswebservice.deployments.service.PlanSequencer;

/**
 * Why a deployment did not succeed, as the Audit Log and the feed for other environments read it from the steps of a
 * plan: the step that {@link PlanSequencer#reasonOf} names, which is the first one by position that failed or was
 * rolled back.
 */
public final class DeploymentOutcomes {

    /** Goes after {@code FROM deployment_plans p}. It makes the columns of {@link #COLUMNS} from that step. */
    public static final String JOIN = """
        LEFT JOIN LATERAL (
            SELECT s.deployer_name, s.failure, s.message
            FROM deployment_steps s
            WHERE s.plan_id = p.id AND s.status IN ('failed', 'rolled_back')
            ORDER BY s.position, s.deployer_name
            LIMIT 1
        ) f ON TRUE
        """;

    public static final String COLUMNS =
        "f.deployer_name AS failed_deployer, f.failure AS failure, f.message AS failure_message";

    private DeploymentOutcomes() {
    }

    /**
     * The step that explains a deployment that did not succeed. {@code failure} is the kind of failure that the deployer
     * reported, {@code failedDeployer} the name of the deployer, and {@code message} the first line of what it said.
     * All three are null if no step failed.
     */
    public record Outcome(String failure, String failedDeployer, String message) {

        public static Outcome read(ResultSet rs) throws SQLException {
            String message = rs.getString("failure_message");
            return new Outcome(
                rs.getString("failure"),
                rs.getString("failed_deployer"),
                message == null || message.isBlank() ? null : PlanSequencer.firstLine(message));
        }
    }
}
