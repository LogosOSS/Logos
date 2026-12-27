package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentPlan;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentStep;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.PlanStatus;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationService;

/**
 * Tells the Logos admins when a deployment ended. The bell shows one item for each deployment, no matter how many
 * deployers took part. The key of the plan makes a repeated call add no second item, and a deployer that reports after
 * its plan has ended changes nothing.
 */
@Component
public class DeploymentNotifier {

    /** The body is a preview of at most two lines; the counts come first, so a long reason is what gets cut. */
    private static final int MAX_BODY_CHARS = 100;

    /** The tag of a build of a commit: {@code <hash>} for main, {@code pr-<number>-<hash>} for a pull request. */
    private static final Pattern COMMIT_BUILD = Pattern.compile("(?:pr-([0-9]{1,9})-)?[0-9a-f]{40}");

    private final NotificationService notifications;

    public DeploymentNotifier(NotificationService notifications) {
        this.notifications = notifications;
    }

    /** Call this once the plan has left {@code running}, with all of its steps. */
    public void planEnded(DeploymentPlan plan, List<DeploymentStep> steps) {
        int updated = (int) steps.stream().filter(step -> step.getStatus().isOk()).count();
        boolean good = plan.getStatus() == PlanStatus.succeeded;
        String outcome = plan.getAbandonedBy() != null ? "abandoned" : plan.getStatus().name();
        Map<String, Object> payload = new LinkedHashMap<>();
        payload.put("plan_id", plan.getId().toString());
        payload.put("number", plan.getNumber());
        payload.put("tag", plan.getTag());
        payload.put("outcome", outcome);
        payload.put("updated", updated);
        payload.put("total", steps.size());
        payload.put("reason", plan.getReason());
        notifications.publishOnce(
            new PublishNotificationRequestDTO(
                good ? "deployment" : "deployment_failed",
                title(plan, outcome),
                body(plan, good, updated, steps.size()),
                payload,
                "webservice",
                null,
                List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN))),
            "deployment-plan:" + plan.getId());
    }

    static String title(DeploymentPlan plan, String outcome) {
        return "Deployment #" + plan.getNumber() + " " + outcome.replace('_', ' ');
    }

    static String body(DeploymentPlan plan, boolean good, int updated, int total) {
        String counts = updated + "/" + total + " deployers updated";
        String lead = good ? "Now runs " + version(plan.getTag()) : null;
        String reason = good ? null : firstLine(plan.getReason());
        String text = lead != null ? lead + " · " + counts : reason != null ? counts + " · " + reason : counts;
        return text.length() > MAX_BODY_CHARS ? text.substring(0, MAX_BODY_CHARS - 1) + "…" : text;
    }

    /**
     * The version as a person reads it. A commit hash says nothing in a bell, so it becomes "a new version"; the page of
     * the deployment shows the exact tag. A release, a pull request build and a moving tag are short and say something.
     */
    static String version(String tag) {
        Matcher commit = COMMIT_BUILD.matcher(tag);
        if (!commit.matches()) {
            return tag;
        }
        return commit.group(1) == null ? "a new version" : "PR " + commit.group(1);
    }

    private static String firstLine(String message) {
        if (message == null || message.isBlank()) {
            return null;
        }
        return message.strip().lines().findFirst().orElse(null);
    }
}
