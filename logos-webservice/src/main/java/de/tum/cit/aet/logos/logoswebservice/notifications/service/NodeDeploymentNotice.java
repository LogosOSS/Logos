package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import java.util.regex.Pattern;
import java.util.stream.Collectors;
import java.util.stream.Stream;

import com.fasterxml.jackson.databind.JsonNode;

import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;

/** The final result of a standalone replacement. Deployment plans have their own summary. */
record NodeDeploymentNotice(JsonNode report) {
    private static final Pattern RUN = Pattern.compile("/runs/([0-9]+)");
    private static final Pattern SENTENCE_END = Pattern.compile("(?<=[.!?])\\s|\\R");

    NotificationType type() {
        return switch (report.get("outcome").asText()) {
            case "succeeded", "unchanged" -> NotificationType.deployment;
            default -> NotificationType.deployment_failed;
        };
    }

    String title() {
        String node = report.get("node").asText();
        String tag = report.get("tag").asText();
        return clip(switch (report.get("outcome").asText()) {
            case "succeeded" -> node + " now runs " + tag;
            case "unchanged" -> node + " already runs " + tag;
            case "rolled_back" -> node + " was rolled back after deploying " + tag;
            default -> "rollback_failed".equals(report.path("failure").asText())
                ? node + " needs manual action: deploying " + tag + " and its rollback failed"
                : "Deploying " + tag + " on " + node + " failed";
        }, 255);
    }

    String body() {
        String requester = report.path("requested_by").asText("").strip();
        var run = RUN.matcher(requester);
        String who = run.find() ? "run " + run.group(1) : clip(requester.lines().findFirst().orElse(""), 60);
        if (type() == NotificationType.deployment_failed) {
            String reason = SENTENCE_END.split(report.path("message").asText("").strip(), 2)[0];
            if (reason.codePointCount(0, reason.length()) > 100) {
                reason = clip(reason, 99).stripTrailing() + "…";
            }
            return lines(reason, who);
        }
        int count = report.path("sole_replica_models").size();
        String models = switch (count) {
            case 0 -> "";
            case 1 -> "1 model had no other node";
            default -> count + " models had no other node";
        };
        return lines(drain(), Stream.of(models, who).filter(s -> !s.isEmpty()).collect(Collectors.joining(" · ")));
    }

    private String drain() {
        if (!report.hasNonNull("drained_requests") || !report.hasNonNull("drain_seconds")) return "";
        long count = report.get("drained_requests").asLong();
        String requests = count == 0 ? "No requests were" : count == 1 ? "1 request was" : count + " requests were";
        return requests + " running; drained in " + report.get("drain_seconds").asLong() + " s.";
    }

    private static String lines(String first, String second) {
        String body = (first + "\n" + second).strip();
        return body.isEmpty() ? null : body;
    }

    private static String clip(String value, int limit) {
        return value.codePointCount(0, value.length()) <= limit ? value : value.substring(0, value.offsetByCodePoints(0, limit));
    }
}
