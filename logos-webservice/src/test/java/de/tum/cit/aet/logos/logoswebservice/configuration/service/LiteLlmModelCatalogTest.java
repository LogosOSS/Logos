package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

import java.io.IOException;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;

import com.fasterxml.jackson.databind.ObjectMapper;

@SuppressWarnings("unchecked")
class LiteLlmModelCatalogTest {
    private static final Instant START = Instant.parse("2026-01-01T00:00:00Z");
    private static final String VALID = """
        {"sample_spec": {}, "fallback_generalizations": {}, "example": {"supports_function_calling": true}}
        """;
    private final HttpClient client = mock(HttpClient.class);
    private final Clock clock = mock(Clock.class);
    private final LiteLlmModelCatalog catalog = new LiteLlmModelCatalog(new ObjectMapper(), client, clock, true);

    @BeforeEach
    void setUp() {
        when(clock.instant()).thenReturn(START);
    }

    private HttpResponse<String> response(int status, String body) {
        HttpResponse<String> response = mock(HttpResponse.class);
        when(response.statusCode()).thenReturn(status);
        when(response.body()).thenReturn(body);
        return response;
    }

    @Test
    void disablingDownloadsSkipsAllNetworkAccess() {
        var disabled = new LiteLlmModelCatalog(new ObjectMapper(), client, clock, false);
        assertThat(disabled.snapshot()).isEmpty();
        verifyNoInteractions(client);
    }

    @Test
    void firstDownloadFailureBacksOffAndRecoversOnTheNextEligibleLookup() throws Exception {
        var success = response(200, VALID);
        when(client.send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class)))
            .thenThrow(new IOException("connection reset")).thenReturn(success);

        assertThat(catalog.snapshot()).isEmpty();
        when(clock.instant()).thenReturn(START.plus(Duration.ofMinutes(4)));
        assertThat(catalog.snapshot()).isEmpty();
        when(clock.instant()).thenReturn(START.plus(Duration.ofMinutes(5)));
        assertThat(catalog.snapshot()).containsOnlyKeys("example");
        verify(client, times(2)).send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class));
    }

    @Test
    void httpFailureKeepsTheLastGoodSnapshotUntilAReplacementIsReady() throws Exception {
        var first = response(200, VALID);
        var unavailable = response(503, "");
        var replacement = response(200, "{\"new-model\":{\"supports_vision\":true}}");
        when(client.send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class)))
            .thenReturn(first, unavailable, replacement);

        var snapshot = catalog.snapshot();
        assertThat(snapshot).containsOnlyKeys("example");
        Instant expires = START.plus(Duration.ofHours(12));
        when(clock.instant()).thenReturn(expires.minusSeconds(1));
        assertThat(catalog.snapshot()).isSameAs(snapshot);
        verify(client).send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class));
        when(clock.instant()).thenReturn(expires);
        assertThat(catalog.snapshot()).isSameAs(snapshot);
        assertThat(catalog.snapshot()).isSameAs(snapshot);
        when(clock.instant()).thenReturn(expires.plus(Duration.ofMinutes(5)));
        assertThat(catalog.snapshot()).containsOnlyKeys("new-model");
        assertThat(snapshot).containsOnlyKeys("example");
        verify(client, times(3)).send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class));
    }

    @ParameterizedTest
    @ValueSource(strings = {"null", "{}", "{", "[]", "{\"sample_spec\":{}}", "{\"example\":null}", "{\"example\":{}}", "{}{}"})
    void invalidResponsesCannotReplaceGoodData(String body) throws Exception {
        var first = response(200, VALID);
        var invalid = response(200, body);
        when(client.send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class))).thenReturn(first, invalid);

        var snapshot = catalog.snapshot();
        when(clock.instant()).thenReturn(START.plus(Duration.ofDays(1)));
        assertThat(catalog.snapshot()).isSameAs(snapshot);
        verify(client, times(2)).send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class));
    }

    @Test
    void anInterruptedFetchKeepsTheInterruptFlag() throws Exception {
        when(client.send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class)))
            .thenThrow(new InterruptedException());
        try {
            assertThat(catalog.snapshot()).isEmpty();
            assertThat(Thread.currentThread().isInterrupted()).isTrue();
        } finally {
            Thread.interrupted();
        }
    }
}
