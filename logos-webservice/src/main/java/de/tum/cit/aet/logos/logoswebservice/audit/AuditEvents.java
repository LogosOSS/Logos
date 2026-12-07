package de.tum.cit.aet.logos.logoswebservice.audit;

import java.time.Instant;
import java.util.List;
import java.util.UUID;

import com.fasterxml.jackson.annotation.JsonInclude;
import com.fasterxml.jackson.annotation.JsonProperty;

/**
 * The Audit Log as the page reads it: the changes of permissions and the deployments, newest first. The deployments are
 * the ones of this environment and, if other environments are set, a copy of theirs. A permission change is one row of
 * the permission history. A deployment is one row too, at the time it started, and shows how it stands now.
 */
public final class AuditEvents {

    public static final String PERMISSION = "permission";
    public static final String DEPLOYMENT = "deployment";

    /** The {@code source} of an entry of this environment. A copy has the host name of the other environment. */
    public static final String LOCAL = "local";

    private AuditEvents() {
    }

    public static boolean isType(String type) {
        return PERMISSION.equals(type) || DEPLOYMENT.equals(type);
    }

    /** One page of the log. {@code nextCursor} is the cursor of the next page, or null on the last one. */
    public record Page(List<Event> events, @JsonProperty("next_cursor") String nextCursor) {
    }

    /**
     * One entry of the log: a change of permissions or a deployment, as {@code type} says. Only the part of its type is
     * set. {@code source} says which environment it comes from: {@link #LOCAL}, or the host name of another environment
     * that this one keeps a copy of.
     */
    @JsonInclude(JsonInclude.Include.NON_NULL)
    public record Event(
        String type,
        @JsonProperty("occurred_at") Instant occurredAt,
        String source,
        Actor actor,
        PermissionChange permission,
        Deployment deployment
    ) {
    }

    /**
     * Who did it. {@code userId} is the user at the time, who can be gone now; {@code name} is the name that Logos knows
     * or knew of the user. A change that Logos made itself (a cascade, a migration) has no user and the role "system".
     * A deployment records no role, and a copy of the deployment of another environment has no user id: the name is
     * what that environment recorded.
     */
    public record Actor(@JsonProperty("user_id") Integer userId, String name, String role) {
    }

    /** A grant or revoke of a model or provider. The names are the ones of the time of the change. */
    public record PermissionChange(
        long id,
        @JsonProperty("team_id") Integer teamId,
        @JsonProperty("team_name") String teamName,
        @JsonProperty("api_key_id") Integer apiKeyId,
        @JsonProperty("scope_type") String scopeType,
        @JsonProperty("scope_id") int scopeId,
        @JsonProperty("scope_name") String scopeName,
        @JsonProperty("target_type") String targetType,
        @JsonProperty("target_id") int targetId,
        @JsonProperty("target_name") String targetName,
        String action,
        String cause
    ) {
    }

    /**
     * Where the image of a deployment comes from. {@code kind} is {@code main} (a build of the main branch),
     * {@code pull_request} (with its number, if the tag has one), {@code release}, {@code moving} (a tag such as
     * {@code latest}, which names no fixed build) or {@code other}.
     */
    public record Build(String kind, @JsonProperty("pull_request") Integer pullRequest) {
    }

    /**
     * A deployment. {@code commit} is the full hash of the commit that the tag was built from, or null for a tag that
     * names none. {@code environment} is the host name of the environment that ran it, as it was recorded (for a copy,
     * the host of the address that this environment reads), or null if none was recorded. {@code environmentName} is
     * the name that the settings of this environment give that environment, such as Dev, or null if they give none.
     *
     * <p>If the deployment did not succeed, {@code failure} is the kind of failure that the deployer reported (such as
     * {@code pull_failed}), {@code failedDeployer} the deployer that reported it and {@code failureMessage} the first
     * line of what it said. All three are null if no step failed, which is also the case for a plan that a person
     * abandoned before a step failed: {@code abandonedBy} names that person then.
     *
     * <p>{@code link} is the address of the page of the deployment in the other environment. A deployment of this
     * environment has none.
     */
    public record Deployment(
        UUID id,
        long number,
        String tag,
        String commit,
        Build build,
        String status,
        String environment,
        @JsonProperty("environment_name") String environmentName,
        String failure,
        @JsonProperty("failed_deployer") String failedDeployer,
        @JsonProperty("failure_message") String failureMessage,
        @JsonProperty("abandoned_by") String abandonedBy,
        @JsonProperty("finished_at") Instant finishedAt,
        String link
    ) {
    }

    /**
     * The name of this environment and the other environments that it keeps a copy of, with how the last read went. An
     * environment that was taken out of the settings stays in the list while its copies are in the log.
     *
     * @param name the name of this environment, such as Prod, or null if none is set
     */
    public record Sources(String name, List<PeerSource> peers) {
    }

    /**
     * @param id            the host name of the other environment, which is also its {@code source}
     * @param name          the name that the settings give it, such as Dev, or null if they give none or no longer
     *                      name it
     * @param configured    whether the settings still name it
     * @param lastAttemptAt when the last read started, or null if none has
     * @param lastSuccessAt when a read last ended without an error
     * @param lastError     why the last read failed, or null if it did not
     */
    public record PeerSource(
        String id,
        String name,
        boolean configured,
        @JsonProperty("last_attempt_at") Instant lastAttemptAt,
        @JsonProperty("last_success_at") Instant lastSuccessAt,
        @JsonProperty("last_error") String lastError
    ) {
    }
}
