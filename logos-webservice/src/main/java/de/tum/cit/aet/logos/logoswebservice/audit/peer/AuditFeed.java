package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.time.Instant;
import java.util.List;
import java.util.UUID;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import com.fasterxml.jackson.annotation.JsonProperty;

/**
 * The deployments of this environment as another environment reads them to keep a copy: every plan, oldest activity
 * first, with the step that explains a plan that did not succeed. It has no user ids, no logs and no steps of the
 * deployers.
 */
public final class AuditFeed {

    private AuditFeed() {
    }

    /** One page. {@code nextCursor} is what the next page asks for, or null on the last page. */
    public record Page(List<Deployment> deployments, @JsonProperty("next_cursor") String nextCursor) {
    }

    /**
     * A deployment as it stands now. {@code lastActivityAt} moves forward each time a step reports, and with it the
     * deployment moves to the end of the feed, so a reader that remembers where it stopped sees every change.
     */
    public record Deployment(
        UUID id,
        long number,
        String tag,
        String status,
        String initiator,
        @JsonProperty("abandoned_by") String abandonedBy,
        String failure,
        @JsonProperty("failed_deployer") String failedDeployer,
        @JsonProperty("failure_message") String failureMessage,
        @JsonProperty("created_at") Instant createdAt,
        @JsonProperty("finished_at") Instant finishedAt,
        @JsonProperty("last_activity_at") Instant lastActivityAt
    ) {
    }

    /** Where a page ended: the last activity and the id of the last deployment, as {@code <microseconds>_<id>}. */
    public record Cursor(Instant at, UUID id) {

        private static final Pattern FORMAT =
            Pattern.compile("([0-9]{1,18})_([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})");
        private static final long MICROS = 1_000_000L;

        /** Reads a cursor that {@link #encode()} made, or fails with {@link IllegalArgumentException}. */
        public static Cursor parse(String text) {
            Matcher matcher = text == null ? null : FORMAT.matcher(text);
            if (matcher == null || !matcher.matches()) {
                throw new IllegalArgumentException("Not a cursor.");
            }
            long micros = Long.parseLong(matcher.group(1));
            return new Cursor(
                Instant.ofEpochSecond(micros / MICROS, (micros % MICROS) * 1000), UUID.fromString(matcher.group(2)));
        }

        public String encode() {
            long micros = Math.addExact(Math.multiplyExact(at.getEpochSecond(), MICROS), at.getNano() / 1000);
            return micros + "_" + id;
        }
    }
}
