package de.tum.cit.aet.logos.logoswebservice.audit;

import java.time.Instant;
import java.util.List;
import java.util.UUID;

import com.fasterxml.jackson.annotation.JsonInclude;
import com.fasterxml.jackson.annotation.JsonProperty;

/**
 * The Audit Log as the page reads it: the changes of permissions and the deployments that changed something, newest
 * first (see {@link DeploymentChanges}). A permission change is one row of the permission history. A deployment is one
 * row too, at the time it started, and shows how it stands now.
 */
public final class AuditEvents {

    public static final String PERMISSION = "permission";
    public static final String DEPLOYMENT = "deployment";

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
     * set.
     */
    @JsonInclude(JsonInclude.Include.NON_NULL)
    public record Event(
        String type,
        @JsonProperty("occurred_at") Instant occurredAt,
        Actor actor,
        PermissionChange permission,
        Deployment deployment
    ) {
    }

    /**
     * Who did it. {@code userId} is the id of the user at the time, which can belong to someone else or to no one now;
     * {@code name} is the name that the user had at the time, as recorded with the entry, or null if none was recorded.
     * A change that Logos made itself (a cascade, a migration) has no user and the role "system". A deployment records
     * no role.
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
     * names none.
     *
     * <p>If the deployment did not succeed, {@code failure} is the kind of failure that the deployer reported (such as
     * {@code pull_failed}), {@code failedDeployer} the deployer that reported it and {@code failureMessage} the first
     * line of what it said. All three are null if no step failed, which is also the case for a plan that an admin
     * abandoned before a step failed: {@code abandonedBy} names the admin then.
     */
    public record Deployment(
        UUID id,
        long number,
        String tag,
        String commit,
        Build build,
        String status,
        String failure,
        @JsonProperty("failed_deployer") String failedDeployer,
        @JsonProperty("failure_message") String failureMessage,
        @JsonProperty("abandoned_by") String abandonedBy,
        @JsonProperty("finished_at") Instant finishedAt
    ) {
    }
}
