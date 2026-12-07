package de.tum.cit.aet.logos.logoswebservice.audit;

import java.time.Instant;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * The place after which the next page of the Audit Log goes on. The log is ordered by time, newest first; entries of the
 * same time go permission changes first, then deployments of this environment, then copies of the deployments of other
 * environments, and the higher id first. The cursor is the position of the last entry of a page:
 * {@code <microseconds since the epoch>-<rank of the kind>-<id>}. A client hands it back as it got it.
 *
 * @param at   when the entry happened, to the microsecond, which is what the database keeps
 * @param rank 0 for a permission change, 1 for a deployment of this environment, 2 for a copy of the deployment of
 *             another environment: the order of the kinds among entries of the same time
 * @param id   the id of a permission change or of a copy, or the number of a deployment of this environment
 */
public record AuditCursor(Instant at, int rank, long id) {

    private static final Pattern FORMAT = Pattern.compile("([0-9]{1,18})-([012])-([0-9]{1,18})");
    private static final long MICROS = 1_000_000L;

    /** Reads a cursor that {@link #encode()} made, or fails with {@link IllegalArgumentException}. */
    public static AuditCursor parse(String text) {
        Matcher matcher = text == null ? null : FORMAT.matcher(text);
        if (matcher == null || !matcher.matches()) {
            throw new IllegalArgumentException("Not a cursor.");
        }
        long micros = Long.parseLong(matcher.group(1));
        return new AuditCursor(
            Instant.ofEpochSecond(micros / MICROS, (micros % MICROS) * 1000),
            Integer.parseInt(matcher.group(2)),
            Long.parseLong(matcher.group(3)));
    }

    public String encode() {
        long micros = Math.addExact(Math.multiplyExact(at.getEpochSecond(), MICROS), at.getNano() / 1000);
        return micros + "-" + rank + "-" + id;
    }
}
