package de.tum.cit.aet.logos.logoswebservice.operations.service;

import java.time.Instant;
import java.time.ZoneId;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.List;

import de.tum.cit.aet.logos.logoswebservice.operations.repository.PublicLocalRequestArrivalsProjection;

/** Mean arrivals per occurrence of a Berlin clock hour; never publishes individual dated buckets. */
public record PublicLocalRequestArrivals(List<Hour> hours) {
    private static final ZoneId ZONE = ZoneId.of("Europe/Berlin");
    public record Hour(int hour, double regular, double agent, double benchmark) {}

    /** Only complete hours within the selected window are eligible, and never its most recent 24h. */
    static Instant cutoff(Instant now) {
        return now.truncatedTo(ChronoUnit.HOURS).minus(24, ChronoUnit.HOURS);
    }

    static Instant lowerBound(String days, Instant now, Instant firstLoggedHour) {
        if ("all".equals(days)) return firstLoggedHour;
        Instant start = now.minus(Integer.parseInt(days), ChronoUnit.DAYS);
        Instant wholeHour = start.truncatedTo(ChronoUnit.HOURS);
        if (!wholeHour.equals(start)) wholeHour = wholeHour.plus(1, ChronoUnit.HOURS);
        return wholeHour.isAfter(firstLoggedHour) ? wholeHour : firstLoggedHour;
    }

    static PublicLocalRequestArrivals summarize(Instant from, Instant until, List<PublicLocalRequestArrivalsProjection> rows) {
        if (!from.isBefore(until)) return new PublicLocalRequestArrivals(List.of());
        long[][] totals = new long[24][3];
        int[] occurrences = new int[24];
        // Iterate real elapsed hours: both autumn 02:00 occurrences count; spring's missing 02:00 does not.
        for (Instant t = from; t.isBefore(until); t = t.plus(1, ChronoUnit.HOURS)) {
            occurrences[t.atZone(ZONE).getHour()]++;
        }
        for (var row : rows) {
            Instant bucket = row.getBucket();
            if (bucket.isBefore(from) || !bucket.isBefore(until)) continue;
            var sums = totals[bucket.atZone(ZONE).getHour()];
            sums[0] += row.getRegular();
            sums[1] += row.getAgent();
            sums[2] += row.getBenchmark();
        }
        var result = new ArrayList<Hour>();
        for (int h = 0; h < 24; h++) {
            double n = occurrences[h];
            if (n > 0) result.add(new Hour(h, totals[h][0] / n, totals[h][1] / n, totals[h][2] / n));
        }
        return new PublicLocalRequestArrivals(List.copyOf(result));
    }
}
