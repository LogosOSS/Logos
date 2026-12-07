package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.time.Instant;
import java.time.format.DateTimeParseException;
import java.util.Optional;
import java.util.Set;
import java.util.UUID;
import java.util.regex.Pattern;

import com.fasterxml.jackson.databind.JsonNode;

/**
 * A deployment of another environment, read from its feed and checked. The other environment can run code that nobody
 * reviewed, so nothing it sends is trusted beyond display: a value that does not fit is dropped, text is cut to what
 * the table keeps and loses its control characters, and no time is in the future (an entry from the future would stay
 * at the top of the log, and would push the place where the next read starts out of reach).
 *
 * @param remoteId       the id of the plan in the other environment
 * @param lastActivityAt when the plan last changed there; the reader remembers the newest one
 */
record PeerDeployment(
    UUID remoteId,
    long number,
    String tag,
    String status,
    String initiator,
    String abandonedBy,
    String failure,
    String failedDeployer,
    String failureMessage,
    Instant createdAt,
    Instant finishedAt,
    Instant lastActivityAt
) {

    private static final Set<String> STATUSES = Set.of("running", "succeeded", "failed", "rolled_back");
    private static final Pattern FAILURE_CODE = Pattern.compile("[a-z_]{1,40}");

    /**
     * Reads one entry of the feed, or returns empty if it is not a deployment.
     *
     * @param now the time of the reader: the latest that any time of the entry may be
     */
    static Optional<PeerDeployment> parse(JsonNode node, Instant now) {
        if (node == null || !node.isObject()) {
            return Optional.empty();
        }
        UUID id;
        try {
            id = UUID.fromString(node.path("id").asText(""));
        } catch (IllegalArgumentException e) {
            return Optional.empty();
        }
        JsonNode number = node.get("number");
        String tag = clean(text(node, "tag"), 128);
        String status = text(node, "status");
        Instant created = instant(node, "created_at");
        Instant activity = instant(node, "last_activity_at");
        if (number == null || !number.isIntegralNumber() || !number.canConvertToLong() || number.asLong() < 0
                || tag == null || status == null || !STATUSES.contains(status) || created == null || activity == null) {
            return Optional.empty();
        }
        created = earlier(created, now);
        Instant finished = instant(node, "finished_at");
        if (finished != null) {
            finished = earlier(finished, now);
            if (finished.isBefore(created)) {
                finished = created;
            }
        }
        String initiator = clean(text(node, "initiator"), 200);
        String failure = clean(text(node, "failure"), 40);
        return Optional.of(new PeerDeployment(
            id,
            number.asLong(),
            tag,
            status,
            initiator == null ? "unknown" : initiator,
            clean(text(node, "abandoned_by"), 200),
            failure != null && FAILURE_CODE.matcher(failure).matches() ? failure : null,
            clean(text(node, "failed_deployer"), 100),
            clean(text(node, "failure_message"), 300),
            created,
            finished,
            earlier(activity, now)));
    }

    private static String text(JsonNode node, String field) {
        JsonNode value = node.get(field);
        return value != null && value.isTextual() ? value.asText() : null;
    }

    private static Instant instant(JsonNode node, String field) {
        String text = text(node, field);
        if (text == null) {
            return null;
        }
        try {
            return Instant.parse(text);
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    private static Instant earlier(Instant time, Instant limit) {
        return time.isAfter(limit) ? limit : time;
    }

    /** Control characters become spaces, the ends are stripped, and the text is cut to {@code max} characters. */
    private static String clean(String text, int max) {
        if (text == null) {
            return null;
        }
        String cleaned = text.replaceAll("\\p{Cntrl}", " ").strip();
        if (cleaned.isEmpty()) {
            return null;
        }
        int characters = cleaned.codePointCount(0, cleaned.length());
        return characters <= max ? cleaned : cleaned.substring(0, cleaned.offsetByCodePoints(0, max));
    }
}
