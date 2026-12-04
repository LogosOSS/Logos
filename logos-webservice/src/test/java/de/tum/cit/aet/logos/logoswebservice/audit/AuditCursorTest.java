package de.tum.cit.aet.logos.logoswebservice.audit;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import java.time.Instant;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;

class AuditCursorTest {

    @Test
    void aCursorIsReadBackAsItWasMadeToTheMicrosecond() {
        Instant at = Instant.parse("2026-12-04T12:34:56.123456Z");
        AuditCursor cursor = new AuditCursor(at, 1, 42);

        // Seconds since the epoch, then the six digits of the microseconds.
        assertThat(cursor.encode()).isEqualTo(at.getEpochSecond() + "123456-1-42");
        assertThat(AuditCursor.parse(cursor.encode())).isEqualTo(cursor);
    }

    @Test
    void aSecondWithoutMicrosecondsKeepsItsSixDigits() {
        Instant at = Instant.parse("2026-12-04T12:34:56.000007Z");

        assertThat(AuditCursor.parse(new AuditCursor(at, 0, 1).encode()).at()).isEqualTo(at);
    }

    @Test
    void aCopyOfTheDeploymentOfAnotherLogosIsTheThirdKind() {
        AuditCursor cursor = new AuditCursor(Instant.parse("2026-12-04T12:34:56.000001Z"), 2, 7);

        assertThat(AuditCursor.parse(cursor.encode())).isEqualTo(cursor);
    }

    @ParameterizedTest
    @ValueSource(strings = {"", " ", "x", "1-3-3", "-1-0-1", "12-0", "12-0-1-1", "12-0--1", "99999999999999999999-0-1",
        "1-0-1 ", "٣-0-1", "1.5-0-1"})
    void somethingElseIsNotACursor(String text) {
        assertThatThrownBy(() -> AuditCursor.parse(text)).isInstanceOf(IllegalArgumentException.class);
    }

    @Test
    void nullIsNotACursor() {
        assertThatThrownBy(() -> AuditCursor.parse(null)).isInstanceOf(IllegalArgumentException.class);
    }
}
