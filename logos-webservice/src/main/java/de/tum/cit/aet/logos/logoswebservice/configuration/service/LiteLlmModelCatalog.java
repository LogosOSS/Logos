package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.util.Collections;
import java.util.Map;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.stereotype.Service;

import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.DeserializationFeature;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.ObjectReader;

/** One catalog per webservice instance, shared by scheduled refreshes and model discovery. */
@Service
public class LiteLlmModelCatalog {
    private static final Logger log = LoggerFactory.getLogger(LiteLlmModelCatalog.class);
    private static final HttpRequest REQUEST = HttpRequest.newBuilder(URI.create(
        "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"))
        .timeout(Duration.ofSeconds(30)).GET().build();

    private final boolean enabled;
    private final ObjectReader reader;
    private final HttpClient client;
    private final Clock clock;
    private Map<String, Map<String, Object>> entries = Map.of();
    private Instant nextFetch = Instant.MIN;

    @Autowired
    public LiteLlmModelCatalog(ObjectMapper mapper, @Value("${logos.model-catalog.enabled:true}") boolean enabled) {
        this(mapper, HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(10)).build(), Clock.systemUTC(), enabled);
    }

    LiteLlmModelCatalog(ObjectMapper mapper, HttpClient client, Clock clock, boolean enabled) {
        this.enabled = enabled;
        this.reader = mapper.readerFor(new TypeReference<Map<String, Map<String, Object>>>() {})
            .with(DeserializationFeature.FAIL_ON_TRAILING_TOKENS);
        this.client = client;
        this.clock = clock;
    }

    // Only the first caller after expiry downloads. Other callers reuse the result, including after a failure.
    synchronized Map<String, Map<String, Object>> snapshot() {
        if (!enabled) return Map.of();
        Instant now = clock.instant();
        if (now.isBefore(nextFetch)) {
            return entries;
        }
        nextFetch = now.plus(Duration.ofMinutes(5));
        try {
            HttpResponse<String> response = client.send(REQUEST, HttpResponse.BodyHandlers.ofString());
            if (response.statusCode() != 200) {
                log.warn("LiteLLM catalog returned HTTP {}", response.statusCode());
                return entries;
            }
            Map<String, Map<String, Object>> updated = reader.readValue(response.body());
            if (updated != null) {
                updated.remove("sample_spec");
                updated.remove("fallback_generalizations");
            }
            if (updated == null || updated.isEmpty()
                    || updated.values().stream().anyMatch(data -> data == null || data.isEmpty())) {
                log.warn("Ignoring empty or invalid LiteLLM model catalog");
                return entries;
            }
            updated.replaceAll((name, data) -> Collections.unmodifiableMap(data));
            entries = Collections.unmodifiableMap(updated);
            nextFetch = now.plus(Duration.ofHours(12));
            log.info("Loaded {} LiteLLM model entries", entries.size());
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        } catch (IOException e) {
            log.warn("Cannot refresh LiteLLM model catalog: {}", e.getMessage());
        }
        return entries;
    }
}
