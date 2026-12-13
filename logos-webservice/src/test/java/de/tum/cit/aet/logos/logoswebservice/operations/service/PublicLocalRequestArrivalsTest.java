package de.tum.cit.aet.logos.logoswebservice.operations.service;

import java.time.Duration;
import java.time.Instant;
import java.util.List;

import org.junit.jupiter.api.Test;

import de.tum.cit.aet.logos.logoswebservice.operations.repository.PublicLocalRequestArrivalsProjection;
import static org.assertj.core.api.Assertions.assertThat;

class PublicLocalRequestArrivalsTest {

    @Test
    void averagesOverElapsedClockHoursIncludingQuietOccurrencesAndBothAutumnHours() {
        var from = Instant.parse("2026-10-24T00:00:00Z");
        var until = from.plus(Duration.ofHours(48));
        var earlier = Instant.parse("2026-10-25T00:00:00Z");
        var later = earlier.plus(Duration.ofHours(1));
        var chart = PublicLocalRequestArrivals.summarize(from, until, List.of(
            row(earlier, 1, 0, 0), row(later, 2, 3, 6), row(until, 900, 0, 0)));
        assertThat(chart.hours()).hasSize(24);
        assertThat(chart.hours().get(2)).isEqualTo(new PublicLocalRequestArrivals.Hour(2, 1, 1, 2));
        assertThat(chart.hours().get(3).regular()).isZero();
    }

    @Test
    void springGapIsNotAZeroTrafficOccurrence() {
        var from = Instant.parse("2026-03-28T00:00:00Z");
        var until = Instant.parse("2026-03-30T00:00:00Z");
        var chart = PublicLocalRequestArrivals.summarize(from, until, List.of(row(from.plusSeconds(3600), 5, 0, 0)));
        assertThat(chart.hours().get(2).regular()).isEqualTo(5.0);
    }

    @Test
    void selectedWindowIsClippedByPublicationDelayAndAvailabilityNotShiftedBack() {
        var now = Instant.parse("2026-11-30T18:17:00Z");
        var first = Instant.parse("2026-01-01T10:00:00Z");
        assertThat(PublicLocalRequestArrivals.cutoff(now)).isEqualTo(Instant.parse("2026-11-29T18:00:00Z"));
        assertThat(PublicLocalRequestArrivals.lowerBound("7", now, first)).isEqualTo(Instant.parse("2026-11-23T19:00:00Z"));
        assertThat(PublicLocalRequestArrivals.lowerBound("all", now, first)).isEqualTo(first);
    }

    private static PublicLocalRequestArrivalsProjection row(Instant bucket, long regular, long agent, long benchmark) {
        return new PublicLocalRequestArrivalsProjection() {
            @Override public Instant getBucket() { return bucket; }
            @Override public long getRegular() { return regular; }
            @Override public long getAgent() { return agent; }
            @Override public long getBenchmark() { return benchmark; }
        };
    }
}
