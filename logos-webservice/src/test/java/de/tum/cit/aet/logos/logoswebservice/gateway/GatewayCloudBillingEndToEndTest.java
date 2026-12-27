package de.tum.cit.aet.logos.logoswebservice.gateway;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.asyncDispatch;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.sql.Timestamp;
import java.time.Duration;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.http.ResponseEntity;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.result.MockMvcResultMatchers;
import org.springframework.web.servlet.mvc.method.annotation.StreamingResponseBody;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.sun.net.httpserver.HttpServer;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.ApiKeyType;

/**
 * The direct-cloud path from admission to billed row, against a stand-in cloud
 * upstream.
 *
 * <p>This is the level the flat-rate regression was invisible at: every unit on
 * either side of the forward passed while each request was still billed one
 * cent with no token counts stored. What these cases assert is the end state a
 * request leaves in the database — the cost the budget actually reads.
 */
@SpringBootTest
@AutoConfigureMockMvc
@Testcontainers
class GatewayCloudBillingEndToEndTest {

    @Autowired
    JdbcTemplate jdbc;

    @Autowired
    MockMvc mvc;

    @Autowired
    GatewayCloudAccounting accounting;

    @Autowired
    GatewayCloudForwarder forwarder;

    @MockitoBean
    JwtDecoder jwtDecoder;

    @Autowired
    ProviderSpendCapService providerSpend;

    @Autowired
    @org.springframework.beans.factory.annotation.Qualifier("gatewayResponseExecutor")
    org.springframework.core.task.AsyncTaskExecutor responseExecutor;

    @Container
    @SuppressWarnings("resource")
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>("postgres:17")
            .withDatabaseName("logosdb")
            .withUsername("postgres")
            .withPassword("root");

    @DynamicPropertySource
    @SuppressWarnings("unused")
    static void configureProperties(DynamicPropertyRegistry registry) {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.datasource.driver-class-name", () -> "org.postgresql.Driver");
        registry.add("spring.liquibase.enabled", () -> "true");
        registry.add("spring.liquibase.change-log", () -> "classpath:liquibase/changelog/master.xml");
        registry.add("spring.jpa.hibernate.ddl-auto", () -> "validate");
        registry.add("spring.datasource.hikari.maximum-pool-size", () -> "4");
        registry.add("spring.datasource.hikari.minimum-idle", () -> "1");
        registry.add("logos.orchestrator.internal-secret", () -> "local-spend-test-secret");
    }

    private static final AtomicInteger SEQ = new AtomicInteger(1);
    private static final long RESERVATION = 1_000_000L;
    private static final ObjectMapper MAPPER = new ObjectMapper();

    private HttpServer upstream;
    private final AtomicReference<byte[]> seenRequestBody = new AtomicReference<>();

    /** What the stand-in upstream answers with; set per test. */
    private volatile int responseStatus = 200;
    private volatile String responseContentType = "application/json";
    private volatile String responseBody = "{}";
    /** When set, the upstream sends this after {@link #responseBody}, {@link #tailDelayMs} later. */
    private volatile String responseTail;
    private volatile long tailDelayMs;
    private volatile java.util.concurrent.CountDownLatch responseTailRelease;

    @BeforeEach
    void startUpstream() throws IOException {
        upstream = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        upstream.createContext("/", exchange -> {
            seenRequestBody.set(exchange.getRequestBody().readAllBytes());
            byte[] out = responseBody.getBytes(StandardCharsets.UTF_8);
            exchange.getResponseHeaders().add("Content-Type", responseContentType);
            if (responseTail == null) {
                exchange.sendResponseHeaders(responseStatus, out.length);
                exchange.getResponseBody().write(out);
            } else {
                exchange.sendResponseHeaders(responseStatus, 0);
                exchange.getResponseBody().write(out);
                exchange.getResponseBody().flush();
                try {
                    if (responseTailRelease != null) {
                        responseTailRelease.await(10, java.util.concurrent.TimeUnit.SECONDS);
                    } else {
                        Thread.sleep(tailDelayMs);
                    }
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
                exchange.getResponseBody().write(responseTail.getBytes(StandardCharsets.UTF_8));
            }
            exchange.close();
        });
        upstream.start();
    }

    @AfterEach
    void stopUpstream() {
        if (responseTailRelease != null) responseTailRelease.countDown();
        if (upstream != null) {
            upstream.stop(0);
        }
    }

    @Test
    void softCapUsesExistingFinalizedCostsAndLetsAnAdmittedRequestFinish() throws Exception {
        Fixture f = seedPricedDeployment();
        String modelName = "fixture-model-for-provider-cap";
        jdbc.update("UPDATE models SET name = ? WHERE id = ?", modelName, f.modelId());
        jdbc.update("INSERT INTO model_provider (model_id, provider_id) VALUES (?, ?)", f.modelId(), f.providerId());
        jdbc.update("UPDATE teams SET default_cloud_rpm_limit = 0, default_cloud_tpm_limit = 0 WHERE id = ?",
            f.key().teamId());
        jdbc.update("INSERT INTO team_model_permissions (team_id, model_id) VALUES (?, ?)",
            f.key().teamId(), f.modelId());
        jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (?, ?)",
            f.key().teamId(), f.providerId());
        jdbc.update("""
            INSERT INTO provider_spend_policies (provider_id, effective_month, limit_micro_cents)
            VALUES (?, date_trunc('month', now() AT TIME ZONE 'UTC')::date, 740)
            """, f.providerId());
        providerSpend.refresh();

        mvc.perform(get("/internal/provider-spend/status")).andExpect(MockMvcResultMatchers.status().isUnauthorized());
        var allowed = mvc.perform(get("/internal/provider-spend/status").header("Authorization", "Bearer local-spend-test-secret"))
            .andExpect(MockMvcResultMatchers.status().isOk()).andReturn();
        var initial = MAPPER.readTree(allowed.getResponse().getContentAsString());
        assertThat(initial.path("blocked_provider_ids")).noneMatch(id -> id.asInt() == f.providerId());
        assertThat(initial.path("valid_for_ms").asLong()).isBetween(1L, 5000L);

        responseBody = "{";
        responseTail = """
            "usage":{"prompt_tokens":37,"completion_tokens":0,"total_tokens":37}}
            """;
        responseTailRelease = new java.util.concurrent.CountDownLatch(1);
        String key = jdbc.queryForObject("SELECT key_value FROM api_keys WHERE id = ?", String.class, f.key().id());
        String payload = """
            {"model":"%s","messages":[{"role":"user","content":"hello"}]}
            """.formatted(modelName);
        var first = mvc.perform(post("/openai/chat/completions").header("Authorization", "Bearer " + key)
            .contentType("application/json").content(payload)).andReturn();
        jdbc.update("UPDATE provider_spend_policies SET limit_micro_cents = 0 WHERE provider_id = ?", f.providerId());
        providerSpend.refresh();
        responseTailRelease.countDown();
        mvc.perform(asyncDispatch(first)).andExpect(MockMvcResultMatchers.status().isOk());
        assertThat(seenRequestBody.get()).isNotEmpty();

        int logId = jdbc.queryForObject("SELECT id FROM log_entry WHERE api_key_id = ?", Integer.class, f.key().id());
        assertThat(status(logId)).isEqualTo("success");
        assertThat(usageTokens(logId)).containsEntry("prompt_tokens", 37);
        jdbc.update("UPDATE provider_spend_policies SET limit_micro_cents = 740 WHERE provider_id = ?", f.providerId());
        providerSpend.refresh();
        seenRequestBody.set(null);
        mvc.perform(post("/openai/chat/completions").header("Authorization", "Bearer " + key)
            .contentType("application/json").content(payload)).andExpect(MockMvcResultMatchers.status().isPaymentRequired());
        assertThat(seenRequestBody.get()).isNull();
        var blocked = mvc.perform(get("/internal/provider-spend/status").header("Authorization", "Bearer local-spend-test-secret"))
            .andExpect(MockMvcResultMatchers.status().isOk()).andReturn();
        var blockedIds = MAPPER.readTree(blocked.getResponse().getContentAsString()).path("blocked_provider_ids");
        assertThat(blockedIds).anyMatch(id -> id.asInt() == f.providerId());
    }

    @Test
    void enablingAgainReadsPreviouslyFinalizedCostsInTheUtcMonthExactlyOnce() {
        Fixture f = seedPricedDeployment();
        var now = jdbc.queryForObject("SELECT statement_timestamp()", java.time.OffsetDateTime.class)
            .withOffsetSameInstant(java.time.ZoneOffset.UTC);
        var month = now.toLocalDate().withDayOfMonth(1);
        var start = month.atStartOfDay().atOffset(java.time.ZoneOffset.UTC);
        var end = month.plusMonths(1).atStartOfDay().atOffset(java.time.ZoneOffset.UTC);
        jdbc.update("""
            INSERT INTO log_entry (provider_id, timestamp_request, result_status, cost_finalized, settled_cost_micro_cents)
            VALUES (?, ?, 'success', true, 100),
                   (?, ?, 'timeout', true, 50),
                   (?, ?, 'error', true, 999),
                   (?, ?, 'success', true, 999),
                   (?, ?, 'success', false, 999),
                   (?, ?, NULL, true, 999),
                   (?, ?, 'success', true, NULL)
            """, f.providerId(), start, f.providerId(), start, f.providerId(), start.minusNanos(1000),
            f.providerId(), end, f.providerId(), start, f.providerId(), start, f.providerId(), start);
        assertThat(providerSpend.recordedCosts(f.providerId(), month)).isEqualByComparingTo("150");

        providerSpend.refresh();
        providerSpend.check(f.providerId());
        jdbc.update("INSERT INTO provider_spend_policies VALUES (?, ?, 150)", f.providerId(), month);
        providerSpend.refresh();
        assertThatThrownBy(() -> providerSpend.check(f.providerId())).hasMessageContaining("402");

        jdbc.update("UPDATE provider_spend_policies SET limit_micro_cents = NULL WHERE provider_id = ?", f.providerId());
        providerSpend.refresh();
        providerSpend.check(f.providerId());
        jdbc.update("""
            INSERT INTO log_entry (provider_id, timestamp_request, result_status, cost_finalized, settled_cost_micro_cents)
            VALUES (?, ?, 'success', true, 100)
            """, f.providerId(), start);
        jdbc.update("UPDATE provider_spend_policies SET limit_micro_cents = 250 WHERE provider_id = ?", f.providerId());
        providerSpend.refresh();
        assertThat(providerSpend.recordedCosts(f.providerId(), month)).isEqualByComparingTo("250");
        assertThatThrownBy(() -> providerSpend.check(f.providerId())).hasMessageContaining("402");
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void requestCompletedBeforeRelayBillsProviderUsageOnce(boolean providerError) throws Exception {
        responseContentType = "text/event-stream";
        responseBody = "data: {\"usage\":{\"prompt_tokens\":37,\"completion_tokens\":19},"
            + (providerError ? "\"error\":{\"message\":\"provider failed\"}" : "\"choices\":[]") + "}\n\n";
        Fixture f = seedPricedDeployment();
        byte[] body = requestBody(true);
        int logId = admit(f, body);
        var request = new org.springframework.web.context.request.ServletWebRequest(
            new org.springframework.mock.web.MockHttpServletRequest());
        var settled = new java.util.concurrent.CountDownLatch(1);
        AtomicInteger callbacks = new AtomicInteger();
        ResponseEntity<StreamingResponseBody> response;
        org.springframework.web.context.request.RequestContextHolder.setRequestAttributes(request);
        try {
            response = forwarder.forward(f.deployment(), "/v1/chat/completions", null, "POST", body,
                Map.of("content-type", List.of("application/json")), false,
                result -> {
                    accounting.settleSuccess(logId, result.usage(), result.responseBody(),
                        result.serviceTier(), result.timings());
                    callbacks.incrementAndGet();
                    settled.countDown();
                },
                (error, result) -> {
                    accounting.settleFailure(logId, error, result);
                    callbacks.incrementAndGet();
                    settled.countDown();
                });
        } finally {
            org.springframework.web.context.request.RequestContextHolder.resetRequestAttributes();
        }
        new GatewayRelayCleanup().afterCompletion(request, () -> null);
        assertThat(settled.await(5, java.util.concurrent.TimeUnit.SECONDS)).isTrue();
        assertThat(status(logId)).isEqualTo(providerError ? "error" : "success");
        assertThat(settledCost(logId)).isEqualTo(37 * 20L + 19 * 120L);
        assertThat(usageTokens(logId)).containsEntry("prompt_tokens", 37).containsEntry("completion_tokens", 19);

        assertThatThrownBy(() -> response.getBody().writeTo(new ByteArrayOutputStream()))
            .isInstanceOf(IOException.class);
        new GatewayRelayCleanup().afterCompletion(request, () -> null);
        jdbc.update("UPDATE log_entry SET timestamp_request = NOW() - INTERVAL '2 hours' WHERE id = ?", logId);
        accounting.reconcileStale();
        assertThat(callbacks.get()).isEqualTo(1);
        assertThat(settledCost(logId)).isEqualTo(37 * 20L + 19 * 120L);
        assertThat(usageTokens(logId)).containsEntry("prompt_tokens", 37).containsEntry("completion_tokens", 19);
    }

    @Test
    @org.junit.jupiter.api.Timeout(60)
    void concurrentVirtualResponsesSettleExactlyOnceThroughASmallDatabasePool() throws Exception {
        responseBody = "{\"usage\":{\"prompt_tokens\":37,\"completion_tokens\":19}}";
        Fixture f = seedPricedDeployment();
        // A finite synthetic budget covers every concurrent reservation. The
        // ordinary budget and pricing checks stay enabled throughout this load.
        jdbc.update("UPDATE teams SET default_monthly_budget_micro_cents = ? WHERE id = ?",
            265 * RESERVATION, f.key().teamId());
        GatewayInFlightLimit limit = new GatewayInFlightLimit(264);
        var ready = new java.util.concurrent.CountDownLatch(264);
        var settle = new java.util.concurrent.CountDownLatch(1);
        var callbacks = new AtomicInteger();
        var futures = new java.util.ArrayList<java.util.concurrent.Future<?>>();
        var ids = new java.util.ArrayList<Integer>();
        try {
            for (int i = 0; i < 264; i++) {
                var servlet = new org.springframework.mock.web.MockHttpServletRequest();
                var request = new org.springframework.web.context.request.ServletWebRequest(servlet);
                var lifecycle = GatewayRelayCleanup.begin(servlet, limit.tryAcquire());
                ResponseEntity<StreamingResponseBody> response;
                int id = admit(f);
                ids.add(id);
                org.springframework.web.context.request.RequestContextHolder.setRequestAttributes(request);
                try {
                    response = forwarder.forward(f.deployment(), "/v1/chat/completions", null, "POST", requestBody(false),
                        Map.of("content-type", List.of("application/json")), false, result -> {
                            assertThat(Thread.currentThread().isVirtual()).isTrue();
                            ready.countDown();
                            try {
                                if (!settle.await(30, java.util.concurrent.TimeUnit.SECONDS)) {
                                    throw new AssertionError("Settlement barrier timed out");
                                }
                            } catch (InterruptedException failure) {
                                Thread.currentThread().interrupt();
                                throw new AssertionError(failure);
                            }
                            accounting.settleSuccess(id, result.usage(), result.responseBody(),
                                result.serviceTier(), result.timings());
                            callbacks.incrementAndGet();
                        }, (error, result) -> { throw new AssertionError(error); });
                } finally {
                    org.springframework.web.context.request.RequestContextHolder.resetRequestAttributes();
                }
                futures.add(responseExecutor.submit(() -> {
                    try {
                        response.getBody().writeTo(OutputStream.nullOutputStream());
                        return null;
                    } finally {
                        lifecycle.close();
                    }
                }));
            }
            assertThat(ready.await(15, java.util.concurrent.TimeUnit.SECONDS)).isTrue();
            assertThat(limit.inFlight()).isEqualTo(264);
            long started = System.nanoTime();
            settle.countDown();
            long deadline = started + Duration.ofSeconds(30).toNanos();
            for (var future : futures) future.get(Math.max(1, deadline - System.nanoTime()), java.util.concurrent.TimeUnit.NANOSECONDS);
            assertThat(limit.inFlight()).isZero();
            assertThat(callbacks.get()).isEqualTo(264);
            assertThat(jdbc.queryForObject("SELECT COUNT(*) FROM log_entry WHERE api_key_id = ? "
                + "AND result_status = 'success' AND cost_finalized = TRUE", Integer.class, f.key().id())).isEqualTo(264);
            for (int id : ids) {
                assertThat(settledCost(id)).isEqualTo(37 * 20L + 19 * 120L);
                assertThat(usageTokens(id)).containsEntry("prompt_tokens", 37).containsEntry("completion_tokens", 19);
            }
            System.out.printf("GATEWAY_DB_LOAD responses=264 hikari_max=4 callbacks=%d settle_and_verify_ms=%.1f%n",
                callbacks.get(), (System.nanoTime() - started) / 1_000_000.0);
        } finally {
            settle.countDown();
            org.springframework.web.context.request.RequestContextHolder.resetRequestAttributes();
            for (var future : futures) {
                try { future.get(5, java.util.concurrent.TimeUnit.SECONDS); }
                catch (Exception ignored) { future.cancel(true); }
            }
        }
    }

    // ------------------------------------------------------ non-streaming

    // ------------------------------------------------------------ timings

    @Test
    void reasoningEffort_isStoredOnTheRow() throws Exception {
        Fixture f = seedPricedDeployment();
        Integer withEffort = accounting.admitAndReserve(
            f.key(), f.deployment(), requestBody(false), "BILLING", Instant.now(), "high");
        Integer withoutEffort = accounting.admitAndReserve(
            f.key(), f.deployment(), requestBody(false), "BILLING", Instant.now(), null);

        assertThat(jdbc.queryForObject(
            "SELECT reasoning_effort FROM log_entry WHERE id = ?", String.class, withEffort)).isEqualTo("high");
        assertThat(jdbc.queryForObject(
            "SELECT reasoning_effort FROM log_entry WHERE id = ?", String.class, withoutEffort)).isNull();
    }

    @Test
    void admissionWait_isDatedFromArrivalSoTheQueueFigureShowsIt() throws Exception {
        // A request that waited for its key lookup and budget check before the
        // row existed must not read as admitted instantly.
        responseBody = "{\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}";
        Fixture f = seedPricedDeployment();
        Instant arrivedAt = Instant.now().minusSeconds(42);
        Integer logId = accounting.admitAndReserve(
            f.key(), f.deployment(), requestBody(false), "BILLING", arrivedAt);
        assertThat(logId).isNotNull();

        runForward(f, requestBody(false));

        Map<String, Object> row = timings(logId);
        assertThat(((Timestamp) row.get("timestamp_request")).toInstant()).isEqualTo(
            arrivedAt.truncatedTo(ChronoUnit.MICROS));
        Double queueSeconds = jdbc.queryForObject(
            "SELECT EXTRACT(EPOCH FROM (timestamp_provider_call - timestamp_request)) "
            + "FROM log_entry WHERE id = ?", Double.class, logId);
        assertThat(queueSeconds).isGreaterThanOrEqualTo(42.0);
    }

    @Test
    void settledRow_carriesTheProviderWindowAndTimeToFirstToken() throws Exception {
        responseContentType = "text/event-stream";
        responseBody = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
            + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"
            + "data: [DONE]\n\n";
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        runForward(f, requestBody(true));

        Map<String, Object> row = timings(logId);
        assertThat(row.values()).doesNotContainNull();
        assertThat(instant(row, "timestamp_request")).isBeforeOrEqualTo(instant(row, "timestamp_forwarding"));
        assertThat(instant(row, "timestamp_forwarding")).isBeforeOrEqualTo(instant(row, "timestamp_provider_call"));
        assertThat(instant(row, "timestamp_provider_call")).isBeforeOrEqualTo(instant(row, "time_at_first_token"));
        assertThat(instant(row, "time_at_first_token"))
            .isBeforeOrEqualTo(instant(row, "timestamp_provider_response"));
        assertThat(instant(row, "timestamp_provider_response"))
            .isBeforeOrEqualTo(instant(row, "timestamp_response"));
    }

    @Test
    void slowClient_doesNotStretchTheProviderTime() throws Exception {
        responseContentType = "text/event-stream";
        responseBody = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
            + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"
            + "data: [DONE]\n\n";
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        ResponseEntity<StreamingResponseBody> response = forward(f, requestBody(true), "/v1/chat/completions");
        response.getBody().writeTo(new OutputStream() {
            @Override
            public void write(int b) throws IOException {
                write(new byte[] {(byte) b}, 0, 1);
            }

            @Override
            public void write(byte[] b, int off, int len) throws IOException {
                try {
                    Thread.sleep(400);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    throw new IOException(e);
                }
            }
        });

        Map<String, Object> row = timings(logId);
        assertThat(Duration.between(instant(row, "timestamp_provider_response"), instant(row, "timestamp_response")))
            .isGreaterThanOrEqualTo(Duration.ofMillis(350));
        assertThat(instant(row, "time_at_first_token"))
            .isBeforeOrEqualTo(instant(row, "timestamp_provider_response"));
    }

    @Test
    void providerWorkDuringABlockedClientWrite_staysInTheProviderTime() throws Exception {
        // The client blocks on the role-only event while the upstream takes
        // 600 ms to send the content; that time is the provider's.
        responseContentType = "text/event-stream";
        responseBody = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n";
        responseTail = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
            + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"
            + "data: [DONE]\n\n";
        tailDelayMs = 600;
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        ResponseEntity<StreamingResponseBody> response = forward(f, requestBody(true), "/v1/chat/completions");
        java.util.concurrent.atomic.AtomicBoolean first = new java.util.concurrent.atomic.AtomicBoolean(true);
        response.getBody().writeTo(new OutputStream() {
            @Override
            public void write(int b) throws IOException {
                write(new byte[] {(byte) b}, 0, 1);
            }

            @Override
            public void write(byte[] b, int off, int len) throws IOException {
                if (first.getAndSet(false)) {
                    try {
                        Thread.sleep(1500);
                    } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                        throw new IOException(e);
                    }
                }
            }
        });

        Map<String, Object> row = timings(logId);
        Instant call = instant(row, "timestamp_provider_call");
        assertThat(Duration.between(call, instant(row, "time_at_first_token")))
            .isGreaterThanOrEqualTo(Duration.ofMillis(550))
            .isLessThan(Duration.ofMillis(1400));
        assertThat(Duration.between(call, instant(row, "timestamp_provider_response")))
            .isGreaterThanOrEqualTo(Duration.ofMillis(550))
            .isLessThan(Duration.ofMillis(1400));
        assertThat(Duration.between(instant(row, "timestamp_provider_response"), instant(row, "timestamp_response")))
            .isGreaterThanOrEqualTo(Duration.ofMillis(300));
    }

    @Test
    void failedUpstream_keepsItsProviderWindow() throws Exception {
        // An upstream error took provider time; without the window it would be
        // read as time spent waiting inside Logos.
        responseStatus = 500;
        responseBody = "{\"error\":\"boom\"}";
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        runForward(f, requestBody(false));

        Map<String, Object> row = timings(logId);
        assertThat(status(logId)).isEqualTo("error");
        assertThat(row.get("timestamp_provider_call")).isNotNull();
        assertThat(row.get("timestamp_provider_response")).isNotNull();
    }

    @Test
    void jsonCompletion_isBilledFromItsReportedTokens() throws Exception {
        responseBody = """
            {"id":"chatcmpl-1","choices":[{"message":{"content":"hi"}}],
             "usage":{"prompt_tokens":1000,"completion_tokens":300,"total_tokens":1300}}""";
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        String delivered = runForward(f, requestBody(false));

        var usage = MAPPER.readTree(delivered).path("usage");
        assertThat(usage.path("prompt_tokens").asInt()).isEqualTo(1000);
        assertThat(usage.path("completion_tokens").asInt()).isEqualTo(300);
        assertThat(usage.path("cost").asDouble()).isEqualTo(0.00056);
        assertThat(usage.path("cost_currency").asText()).isEqualTo("USD");
        assertThat(cost(logId)).isEqualTo(20_000L + 36_000L);
        assertThat(usageTokens(logId)).containsExactlyInAnyOrderEntriesOf(Map.of(
            "prompt_tokens", 1000, "completion_tokens", 300, "total_tokens", 1300));
    }

    @Test
    void jsonCompletion_costReflectsTheActualSizeOfEachRequest() throws Exception {
        // The regression's signature was a constant charge: every call cost the
        // same cent no matter how much it consumed.
        Fixture f = seedPricedDeployment();

        responseBody = "{\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}";
        int smallId = admit(f);
        runForward(f, requestBody(false));

        responseBody = "{\"usage\":{\"prompt_tokens\":100000,\"completion_tokens\":5000}}";
        int largeId = admit(f);
        runForward(f, requestBody(false));

        assertThat(cost(smallId)).isEqualTo(2_000L + 1_200L);
        assertThat(cost(largeId)).isEqualTo(2_000_000L + 600_000L);
        assertThat(cost(largeId)).isGreaterThan(cost(smallId));
        assertThat(List.of(cost(smallId), cost(largeId))).doesNotContain(RESERVATION);
    }

    @Test
    void cachedPromptTokens_reachPricingAsACacheRead() throws Exception {
        Fixture f = seedPricedDeployment();
        seedPrice(f.modelId(), f.providerId(), "billed_input_cache_read", 2000);
        responseBody = """
            {"usage":{"prompt_tokens":1000,"completion_tokens":300,
                      "prompt_tokens_details":{"cached_tokens":800}}}""";
        int logId = admit(f);

        runForward(f, requestBody(false));

        // Losing the cache name would bill all 1000 prompt tokens at the full rate.
        assertThat(cost(logId)).isEqualTo(4_000L + 1_600L + 36_000L);
        assertThat(usageTokens(logId)).containsEntry("prompt_cached_tokens", 800);
    }

    @Test
    void flexResponse_isStoredWithItsTierAndBilledAtTheFlexRate() throws Exception {
        // The provider echoes the tier it served. Pricing must prefer the flex
        // rows, or the client pays full price for a request the provider
        // discounted.
        responseBody = """
            {"usage":{"prompt_tokens":1000,"completion_tokens":300},
             "service_tier":"flex"}""";
        Fixture f = seedPricedDeployment();
        seedPrice(f.modelId(), f.providerId(), "billed_input_uncached", 10000, "flex");
        seedPrice(f.modelId(), f.providerId(), "billed_output_text", 60000, "flex");
        int logId = admit(f);

        runForward(f, requestBody(false));

        assertThat(serviceTier(logId)).isEqualTo("flex");
        assertThat(cost(logId)).isEqualTo(10_000L + 18_000L);
        // The default rows stay available as fallback, but must not be picked.
        assertThat(cost(logId)).isNotEqualTo(20_000L + 36_000L);
    }

    // ---------------------------------------------------------- streaming

    @Test
    void sseStream_isBilledFromTheTerminalUsageChunk() throws Exception {
        responseContentType = "text/event-stream";
        responseBody = """
            data: {"choices":[{"delta":{"content":"hi"}}]}

            data: {"choices":[],"usage":{"prompt_tokens":800,"completion_tokens":200}}

            data: [DONE]

            """;
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        String delivered = runForward(f, requestBody(true));

        String usageLine = delivered.lines()
            .filter(l -> l.startsWith("data:") && l.contains("\"usage\""))
            .findFirst()
            .orElseThrow();
        var usage = MAPPER.readTree(usageLine.substring(5).strip()).path("usage");
        assertThat(usage.path("prompt_tokens").asInt()).isEqualTo(800);
        assertThat(usage.path("cost").asDouble()).isEqualTo(0.0004);
        assertThat(usage.path("cost_currency").asText()).isEqualTo("USD");
        assertThat(delivered).contains("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}");
        assertThat(delivered).contains("data: [DONE]");
        assertThat(cost(logId)).isEqualTo(16_000L + 24_000L);
        assertThat(usageTokens(logId)).containsExactlyInAnyOrderEntriesOf(Map.of(
            "prompt_tokens", 800, "completion_tokens", 200));
    }

    @Test
    void streamingRequest_asksTheUpstreamToReportUsage() throws Exception {
        // Without this the stream ends with no counts at all and the request
        // cannot be priced.
        responseContentType = "text/event-stream";
        responseBody = "data: [DONE]\n\n";
        Fixture f = seedPricedDeployment();
        admit(f);

        runForward(f, requestBody(true));

        JsonNode sent = MAPPER.readTree(seenRequestBody.get());
        assertThat(sent.path("stream_options").path("include_usage").asBoolean()).isTrue();
        assertThat(sent.path("model").asText()).isEqualTo("m");
    }

    @Test
    void nonStreamingRequest_isForwardedUnchanged() throws Exception {
        responseBody = "{\"usage\":{\"prompt_tokens\":5}}";
        Fixture f = seedPricedDeployment();
        admit(f);

        byte[] original = requestBody(false);
        runForward(f, original);

        assertThat(MAPPER.readTree(seenRequestBody.get()).has("stream_options")).isFalse();
        assertThat(MAPPER.readTree(seenRequestBody.get())).isEqualTo(MAPPER.readTree(original));
    }

    @Test
    void responsesSurface_doesNotGetStreamOptions() throws Exception {
        // The Responses API rejects stream_options as unknown; it reports usage
        // on its terminal event instead.
        responseContentType = "text/event-stream";
        responseBody = """
            data: {"type":"response.completed","response":{"usage":{"input_tokens":64,"output_tokens":12}}}

            """;
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        runForward(f, requestBody(true), "/v1/responses");

        assertThat(MAPPER.readTree(seenRequestBody.get()).has("stream_options")).isFalse();
        assertThat(cost(logId)).isEqualTo(64L * 20_000 / 1000 + 12L * 120_000 / 1000);
    }

    @Test
    void responsesStream_withFlexTier_isBilledAtTheFlexRate() throws Exception {
        // The tier rides in the terminal event, nested where the usage is.
        responseContentType = "text/event-stream";
        responseBody = """
            data: {"type":"response.completed","response":{"service_tier":"flex","usage":{"input_tokens":64,"output_tokens":12}}}

            """;
        Fixture f = seedPricedDeployment();
        seedPrice(f.modelId(), f.providerId(), "billed_input_uncached", 10000, "flex");
        seedPrice(f.modelId(), f.providerId(), "billed_output_text", 60000, "flex");
        int logId = admit(f);

        runForward(f, requestBody(true), "/v1/responses");

        assertThat(serviceTier(logId)).isEqualTo("flex");
        assertThat(cost(logId)).isEqualTo(64L * 10_000 / 1000 + 12L * 60_000 / 1000);
    }

    @Test
    void imageAndAudioSurfaces_doNotGetStreamOptions() throws Exception {
        // stream_options belongs to Chat Completions; other direct-cloud
        // surfaces may reject it as unknown.
        responseBody = "{\"data\":[]}";
        Fixture f = seedPricedDeployment();
        admit(f, requestBody(true));

        runForward(f, requestBody(true), "/v1/images/generations");

        assertThat(MAPPER.readTree(seenRequestBody.get()).has("stream_options")).isFalse();
    }

    @Test
    void surfaceCompatibilityIsDecidedPositively() {
        assertThat(GatewayCloudForwarder.acceptsStreamOptions(
            "https://x/v1/chat/completions")).isTrue();
        assertThat(GatewayCloudForwarder.acceptsStreamOptions(
            "https://x/openai/deployments/d/chat/completions?api-version=2025-01-01")).isTrue();
        assertThat(GatewayCloudForwarder.acceptsStreamOptions("https://x/v1/responses")).isFalse();
        assertThat(GatewayCloudForwarder.acceptsStreamOptions("https://x/v1/embeddings")).isFalse();
        assertThat(GatewayCloudForwarder.acceptsStreamOptions("https://x/v1/images/generations")).isFalse();
        assertThat(GatewayCloudForwarder.acceptsStreamOptions("https://x/v1/audio/speech")).isFalse();
    }

    @Test
    void deploymentWithoutPrices_keepsTheReservationRatherThanBillingNothing() throws Exception {
        responseBody = "{\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":300}}";
        Fixture f = seedUnpricedDeployment();
        int logId = admit(f);

        runForward(f, requestBody(false));

        assertThat(cost(logId)).isEqualTo(RESERVATION);
        assertThat(billingIssue(logId)).isEqualTo("fallback_missing_price");
        assertThat(usageTokens(logId)).containsEntry("prompt_tokens", 1000);
    }

    // ------------------------------------------------------- fallback paths

    @Test
    void measuredAmountsAtZeroAndAtTheReservationHaveNoBillingIssue() throws Exception {
        responseBody = "{\"usage\":{\"prompt_tokens\":1000}}";
        for (long tariff : List.of(0L, RESERVATION)) {
            Fixture f = seedUnpricedDeployment();
            seedPrice(f.modelId(), f.providerId(), "billed_input_uncached", tariff);
            int logId = admit(f);
            runForward(f, requestBody(false));
            assertThat(cost(logId)).isEqualTo(tariff);
            assertThat(billingIssue(logId)).isNull();
        }
    }

    @Test
    void streamWithoutUsage_keepsTheReservationRatherThanBillingNothing() throws Exception {
        responseContentType = "text/event-stream";
        responseBody = """
            data: {"choices":[{"delta":{"content":"hi"}}]}

            data: [DONE]

            """;
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        runForward(f, requestBody(true));

        assertThat(cost(logId)).isEqualTo(RESERVATION);
        assertThat(billingIssue(logId)).isEqualTo("fallback_missing_usage");
        assertThat(usageTokens(logId)).isEmpty();
        assertThat(status(logId)).isEqualTo("success");
    }

    @Test
    void upstreamError_isNotBilled() throws Exception {
        responseStatus = 500;
        responseBody = "{\"error\":{\"message\":\"upstream exploded\"}}";
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        runForward(f, requestBody(false));

        assertThat(cost(logId)).isZero();
        assertThat(status(logId)).isEqualTo("error");
        assertThat(usageTokens(logId)).isEmpty();
    }

    @Test
    void clientDisconnectMidStream_isBilledFromProviderUsage() throws Exception {
        responseContentType = "text/event-stream";
        responseBody = "data: {\"usage\":{\"prompt_tokens\":10}}\n\n";
        Fixture f = seedPricedDeployment();
        int logId = admit(f);

        ResponseEntity<StreamingResponseBody> response = forward(f, requestBody(true), "/v1/chat/completions");
        assertThatThrownBy(() -> response.getBody().writeTo(new OutputStream() {
            @Override
            public void write(int b) throws IOException {
                throw new IOException("client went away");
            }

            @Override
            public void write(byte[] b, int off, int len) throws IOException {
                throw new IOException("client went away");
            }
        })).isInstanceOf(IOException.class);

        long deadline = System.nanoTime() + Duration.ofSeconds(5).toNanos();
        while (status(logId) == null && System.nanoTime() < deadline) {
            Thread.sleep(10);
        }
        assertThat(status(logId)).isEqualTo("success");
        assertThat(cost(logId)).isEqualTo(200L);
        assertThat(usageTokens(logId)).containsEntry("prompt_tokens", 10);
    }

    // ------------------------------------------------------- payload logging

    @Test
    void fullLoggingKey_storesBothPayloadsAtItsOwnLevel() throws Exception {
        // The key's configured level decides this, not the gateway: a key set to
        // FULL is logged with its payloads exactly as on the orchestrator path.
        responseBody = "{\"id\":\"chatcmpl-1\",\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}";
        Fixture f = seedPricedDeployment("FULL");
        int logId = admit(f);

        runForward(f, requestBody(false));

        assertThat(privacyLevel(logId)).isEqualTo("FULL");
        assertThat(MAPPER.readTree(inputPayload(logId)).path("model").asText()).isEqualTo("m");
        assertThat(MAPPER.readTree(responsePayload(logId)).path("usage").path("prompt_tokens").asInt())
            .isEqualTo(10);
    }

    @Test
    void billingLevelKey_storesNoPayloads() throws Exception {
        responseBody = "{\"usage\":{\"prompt_tokens\":10}}";
        Fixture f = seedPricedDeployment("BILLING");
        int logId = admit(f);

        runForward(f, requestBody(false));

        assertThat(privacyLevel(logId)).isEqualTo("BILLING");
        assertThat(inputPayload(logId)).isNull();
        assertThat(responsePayload(logId)).isNull();
    }

    @Test
    void fullLoggingKey_streamHasNoSingleResponseBodyToStore() throws Exception {
        // A stream is still logged at its level with its request payload; only
        // the response body has no one document to store.
        responseContentType = "text/event-stream";
        responseBody = "data: {\"usage\":{\"prompt_tokens\":9}}\n\ndata: [DONE]\n\n";
        Fixture f = seedPricedDeployment("FULL");
        int logId = admit(f, requestBody(true));

        runForward(f, requestBody(true));

        assertThat(privacyLevel(logId)).isEqualTo("FULL");
        assertThat(MAPPER.readTree(inputPayload(logId)).path("stream").asBoolean()).isTrue();
        assertThat(responsePayload(logId)).isNull();
        // Billing is unaffected either way.
        assertThat(usageTokens(logId)).containsEntry("prompt_tokens", 9);
    }

    @Test
    void fullLoggingKey_nonJsonResponseIsNotStoredAndDoesNotFailTheRequest() throws Exception {
        responseContentType = "text/plain";
        responseBody = "not json at all";
        Fixture f = seedPricedDeployment("FULL");
        int logId = admit(f);

        String delivered = runForward(f, requestBody(false));

        assertThat(delivered).isEqualTo(responseBody);
        assertThat(responsePayload(logId)).isNull();
        assertThat(status(logId)).isEqualTo("success");
    }

    // --------------------------------------------------------------- helpers

    private record Fixture(int modelId, int providerId, GatewayKey key, GatewayDeployment deployment) {
    }

    private byte[] requestBody(boolean stream) {
        return ("{\"model\":\"m\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]"
            + (stream ? ",\"stream\":true" : "") + "}").getBytes(StandardCharsets.UTF_8);
    }

    private int admit(Fixture f) {
        return admit(f, requestBody(false));
    }

    private int admit(Fixture f, byte[] body) {
        Integer id = accounting.admitAndReserve(f.key(), f.deployment(), body);
        assertThat(id).isNotNull();
        assertThat(settledCost(id)).isEqualTo(RESERVATION);
        return id;
    }

    private String runForward(Fixture f, byte[] body) throws IOException {
        return runForward(f, body, "/v1/chat/completions");
    }

    /** Forward and drain the response the way the servlet container would. */
    private String runForward(Fixture f, byte[] body, String path) throws IOException {
        ResponseEntity<StreamingResponseBody> response = forward(f, body, path);
        ByteArrayOutputStream client = new ByteArrayOutputStream();
        response.getBody().writeTo(client);
        return client.toString(StandardCharsets.UTF_8);
    }

    private ResponseEntity<StreamingResponseBody> forward(Fixture f, byte[] body, String path) throws IOException {
        Integer logId = latestLogId(f);
        return forwarder.forward(
            f.deployment(), path, null, "POST", body,
            Map.of("content-type", List.of("application/json")),
            f.key().logsFullPayloads(),
            result -> accounting.settleSuccess(
                logId, result.usage(), result.responseBody(), result.serviceTier(), result.timings()),
            (err, result) -> accounting.settleFailure(logId, err, result));
    }

    @Test
    void interruptedVirtualBodyAccountsForFailureAndRestoresInterrupt() throws Exception {
        assertInterruptedSettlement(false);
    }

    @Test
    void shutdownInterruptDuringSettlementKeepsTheOriginalFailure() throws Exception {
        assertInterruptedSettlement(true);
    }

    private void assertInterruptedSettlement(boolean interruptDuringSettlement) throws Exception {
        // Binary bodies pass through immediately, so the barrier proves the relay is waiting for more bytes.
        responseContentType = "application/octet-stream";
        responseBody = "first";
        responseTail = "last";
        responseTailRelease = new java.util.concurrent.CountDownLatch(1);
        Fixture f = seedPricedDeployment();
        int logId = admit(f);
        var response = forward(f, requestBody(false), "/v1/chat/completions");
        var firstByte = new java.util.concurrent.CountDownLatch(1);
        var finished = new java.util.concurrent.CountDownLatch(1);
        var interrupted = new java.util.concurrent.atomic.AtomicBoolean();
        AtomicReference<Throwable> failure = new AtomicReference<>();
        Thread relay = Thread.ofVirtual().start(() -> {
            try {
                response.getBody().writeTo(new OutputStream() {
                    @Override public void write(int b) { firstByte.countDown(); }
                    @Override public void write(byte[] b, int off, int len) { firstByte.countDown(); }
                });
            } catch (Throwable e) {
                failure.set(e);
            } finally {
                interrupted.set(Thread.currentThread().isInterrupted());
                finished.countDown();
            }
        });
        try {
            assertThat(firstByte.await(5, java.util.concurrent.TimeUnit.SECONDS)).isTrue();
            if (interruptDuringSettlement) {
                interruptBlockedSettlement(logId, relay);
            } else {
                relay.interrupt();
            }
            assertThat(finished.await(5, java.util.concurrent.TimeUnit.SECONDS)).isTrue();
            assertThat(failure.get()).isInstanceOf(java.io.InterruptedIOException.class);
            assertThat(interrupted.get()).isTrue();
            assertThat(status(logId)).isEqualTo("error");
            assertThat(settledCost(logId)).isZero();
            assertThat(jdbc.queryForObject("SELECT cost_finalized FROM log_entry WHERE id = ?",
                Boolean.class, logId)).isTrue();
        } finally {
            relay.interrupt();
            relay.join(5000);
            responseTailRelease.countDown();
        }
    }

    // Hold the log row until PostgreSQL confirms the failure callback is
    // writing it. A second shutdown interrupt can now hit JDBC deterministically.
    private void interruptBlockedSettlement(int logId, Thread relay) throws Exception {
        try (var connection = java.sql.DriverManager.getConnection(postgres.getJdbcUrl(),
                postgres.getUsername(), postgres.getPassword())) {
            connection.setAutoCommit(false);
            try (var lock = connection.prepareStatement("SELECT id FROM log_entry WHERE id = ? FOR UPDATE");
                 var waiters = connection.prepareStatement("SELECT EXISTS (SELECT 1 FROM pg_locks "
                     + "WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))")) {
                lock.setInt(1, logId);
                try (var row = lock.executeQuery()) {
                    assertThat(row.next()).isTrue();
                }
                relay.interrupt();
                long start = System.nanoTime();
                while (true) {
                    try (var row = waiters.executeQuery()) {
                        if (row.next() && row.getBoolean(1)) break;
                    }
                    assertThat(System.nanoTime() - start).as("JDBC settlement did not reach the locked row")
                        .isLessThan(java.util.concurrent.TimeUnit.SECONDS.toNanos(5));
                    Thread.sleep(5);
                }
                relay.interrupt();
            } finally {
                connection.rollback();
            }
        }
    }

    /** The reservation this forward belongs to — the one the controller just made. */
    private Integer latestLogId(Fixture f) {
        return jdbc.queryForObject(
            "SELECT id FROM log_entry WHERE api_key_id = ? ORDER BY id DESC LIMIT 1",
            Integer.class, f.key().id());
    }

    @ParameterizedTest
    @ValueSource(booleans = {true, false})
    void existingKeyCanCallConfirmedEuAliasUntilTeamTightensPrivacy(boolean custom) throws Exception {
        Fixture f = seedPricedDeployment();
        String alias = "regional-" + f.modelId();
        jdbc.update("INSERT INTO model_aliases (model_id, alias) VALUES (?, ?)", f.modelId(), alias);
        jdbc.update("INSERT INTO model_provider (model_id, provider_id) VALUES (?, ?)", f.modelId(), f.providerId());
        jdbc.update("UPDATE providers SET privacy_level = 'CLOUD_IN_EU_BY_US_PROVIDER' WHERE id = ?", f.providerId());
        jdbc.update("UPDATE teams SET privacy_scope = 'EU', default_cloud_rpm_limit = 0, default_cloud_tpm_limit = 0 WHERE id = ?", f.key().teamId());
        jdbc.update("UPDATE api_keys SET use_custom_permissions = ? WHERE id = ?", custom, f.key().id());
        if (custom) {
            jdbc.update("INSERT INTO api_key_model_permissions (api_key_id, model_id) VALUES (?, ?)", f.key().id(), f.modelId());
            jdbc.update("INSERT INTO api_key_provider_permissions (api_key_id, provider_id) VALUES (?, ?)", f.key().id(), f.providerId());
        } else {
            jdbc.update("INSERT INTO team_model_permissions (team_id, model_id) VALUES (?, ?)", f.key().teamId(), f.modelId());
            jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (?, ?)", f.key().teamId(), f.providerId());
        }
        String key = jdbc.queryForObject("SELECT key_value FROM api_keys WHERE id = ?", String.class, f.key().id());
        var request = post("/openai/chat/completions")
            .header("Authorization", "Bearer " + key).contentType("application/json")
            .content("{\"model\":\"" + alias + "\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}");
        mvc.perform(request).andExpect(MockMvcResultMatchers.status().isNotFound());
        assertThat(seenRequestBody.get()).isNull();
        jdbc.update("UPDATE providers SET eu_processing_verified = true WHERE id = ?", f.providerId());
        var result = mvc.perform(request).andReturn();
        mvc.perform(asyncDispatch(result))
            .andExpect(MockMvcResultMatchers.status().isOk());
        assertThat(seenRequestBody.getAndSet(null)).isNotEmpty();
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = ?", f.key().teamId());
        mvc.perform(request).andExpect(MockMvcResultMatchers.status().isNotFound());
        assertThat(seenRequestBody.get()).isNull();
    }

    private void grantModels(Fixture f, int... modelIds) {
        jdbc.update("UPDATE teams SET default_cloud_rpm_limit=0, default_cloud_tpm_limit=0 WHERE id=?", f.key().teamId());
        jdbc.update("INSERT INTO team_provider_permissions(team_id, provider_id) VALUES (?,?)",
            f.key().teamId(), f.providerId());
        for (int id : modelIds) {
            jdbc.update("INSERT INTO model_provider(model_id,provider_id) VALUES (?,?)", id, f.providerId());
            jdbc.update("INSERT INTO team_model_permissions(team_id,model_id) VALUES (?,?)", f.key().teamId(), id);
        }
    }

    private JsonNode imageCall(Fixture f, String path, String body) throws Exception {
        String key = jdbc.queryForObject("SELECT key_value FROM api_keys WHERE id=?", String.class, f.key().id());
        var result = mvc.perform(post(path).header("Authorization", "Bearer " + key)
            .contentType("application/json").content(body)).andReturn();
        return MAPPER.readTree(mvc.perform(asyncDispatch(result)).andExpect(MockMvcResultMatchers.status().isOk())
            .andReturn().getResponse().getContentAsByteArray());
    }

    @Test
    void directImageLedgerAndClientPriceIncludeImageOutputTokens() throws Exception {
        Fixture f = seedPricedDeployment();
        grantModels(f, f.modelId());
        seedPrice(f.modelId(), f.providerId(), "billed_output_image_tokens", 300000);
        responseBody = """
            {"data":[{"b64_json":"test"}],"usage":{"input_tokens":7,"output_tokens":7,
            "output_tokens_details":{"image_tokens":5,"text_tokens":2}}}
            """;
        String model = jdbc.queryForObject("SELECT name FROM models WHERE id=?", String.class, f.modelId());
        JsonNode response = imageCall(f, "/v1/images/generations", "{\"model\":\"" + model + "\",\"prompt\":\"circle\"}");
        int log = latestLogId(f);
        assertThat(response.path("usage").path("cost").asDouble()).isEqualTo(1880 / 100_000_000.0);
        assertThat(settledCost(log)).isEqualTo(1880L);
        assertThat(cost(log)).isEqualTo(1880L);
        assertThat(usageTokens(log)).containsEntry("completion_image_tokens", 5);
    }

    @Test
    void imageToolSharesOneLogWithChatAndUsesItsOwnPrices() throws Exception {
        Fixture f = seedPricedDeployment();
        String image = "image-tool-" + f.modelId();
        int toolId = jdbc.queryForObject("INSERT INTO models(name) VALUES(?) RETURNING id", Integer.class, image);
        grantModels(f, f.modelId(), toolId);
        seedPrice(toolId, f.providerId(), "billed_input_uncached", 11000);
        seedPrice(toolId, f.providerId(), "billed_output_text", 13000);
        seedPrice(toolId, f.providerId(), "billed_output_image_tokens", 23000);
        responseBody = """
            {"output":[{"type":"image_generation_call","result":"test"}],"usage":{"input_tokens":2,"output_tokens":3},
            "tool_usage":{"image_gen":{"input_tokens":7,"output_tokens":7,"output_tokens_details":{"text_tokens":2,"image_tokens":5}}}}
            """;
        String chat = jdbc.queryForObject("SELECT name FROM models WHERE id=?", String.class, f.modelId());
        JsonNode response = imageCall(f, "/v1/responses", """
            {"model":"%s","input":"circle","tools":[{"type":"image_generation","model":"%s"}]}
            """.formatted(chat, image));
        int log = latestLogId(f);
        assertThat(response.path("usage").path("cost").asDouble()).isEqualTo(618 / 100_000_000.0);
        assertThat(cost(log)).isEqualTo(618L);
        assertThat(usageTokens(log)).containsEntry("prompt_tokens", 2).containsEntry("completion_tokens", 3);
        assertThat(jdbc.queryForObject("SELECT classification_statistics #>> '{billing,image_tool,model_id}' FROM log_entry WHERE id=?",
            Integer.class, log)).isEqualTo(toolId);
        assertThat(jdbc.queryForObject("SELECT classification_statistics #>> '{billing,image_tool,quantities,completion_image_tokens}' FROM log_entry WHERE id=?",
            String.class, log)).isEqualTo("5");
    }

    @Test
    void unpricedImageToolBooksOneEstimateForTheEntireResponse() throws Exception {
        Fixture f = seedPricedDeployment();
        String image = "image-tool-" + f.modelId();
        int toolId = jdbc.queryForObject("INSERT INTO models(name) VALUES(?) RETURNING id", Integer.class, image);
        grantModels(f, f.modelId(), toolId);
        responseBody = """
            {"output":[{"type":"image_generation_call","result":"test"}],"usage":{"input_tokens":2,"output_tokens":3}}
            """;
        String chat = jdbc.queryForObject("SELECT name FROM models WHERE id=?", String.class, f.modelId());
        JsonNode response = imageCall(f, "/v1/responses", """
            {"model":"%s","input":"circle","tools":[{"type":"image_generation","model":"%s"}]}
            """.formatted(chat, image));
        int log = latestLogId(f);
        assertThat(response.path("usage").has("cost")).isFalse();
        assertThat(cost(log)).isEqualTo(RESERVATION);
        assertThat(billingIssue(log)).isEqualTo("fallback_missing_price");
        assertThat(jdbc.queryForObject("SELECT classification_statistics #>> '{billing,image_tool,quantities,billed_output_images}'"
            + " FROM log_entry WHERE id=?", String.class, log)).isEqualTo("1");
    }

    @Test
    void reportedZeroUsageKeepsZeroClientAndLedgerCostEvenWithoutPrices() throws Exception {
        Fixture f = seedDeployment("FULL", false);
        grantModels(f, f.modelId());
        String model = jdbc.queryForObject("SELECT name FROM models WHERE id=?", String.class, f.modelId());
        responseBody = """
            {"choices":[],"service_tier":"flex","usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}
            """;
        JsonNode response = imageCall(f, "/v1/chat/completions", """
            {"model":"%s","messages":[{"role":"user","content":"hello"}]}
            """.formatted(model));
        assertThat(response.path("usage").path("cost").isNumber()).isTrue();
        assertThat(response.path("usage").path("cost").doubleValue()).isZero();
        int log = latestLogId(f);
        assertThat(serviceTier(log)).isEqualTo("flex");
        assertThat(MAPPER.readTree(responsePayload(log)).path("usage").path("total_tokens").intValue()).isZero();
        assertThat(cost(log)).isZero();
        assertThat(billingIssue(log)).isNull();
    }

    @Test
    void imageWithoutRatesBooksTheEstimateAndOmitsTheUnmeasuredClientPrice() throws Exception {
        Fixture f = seedUnpricedDeployment();
        grantModels(f, f.modelId());
        responseBody = "{\"data\":[{\"b64_json\":\"test\"}]}";
        String model = jdbc.queryForObject("SELECT name FROM models WHERE id=?", String.class, f.modelId());
        JsonNode response = imageCall(f, "/v1/images/generations", "{\"model\":\"" + model + "\",\"prompt\":\"circle\"}");
        int log = latestLogId(f);
        assertThat(response.path("usage").has("cost")).isFalse();
        assertThat(settledCost(log)).isEqualTo(RESERVATION);
        assertThat(cost(log)).isEqualTo(RESERVATION);
        assertThat(billingIssue(log)).isEqualTo("fallback_missing_price");
        assertThat(jdbc.queryForObject("SELECT cost_finalized FROM log_entry WHERE id=?", Boolean.class, log)).isTrue();
    }

    private Fixture seedPricedDeployment() {
        return seedPricedDeployment("BILLING");
    }

    /** Same shape, but no price rows — the deployment nothing can be charged for. */
    private Fixture seedUnpricedDeployment() {
        return seedDeployment("BILLING", false);
    }

    private Fixture seedPricedDeployment(String logLevel) {
        return seedDeployment(logLevel, true);
    }

    private Fixture seedDeployment(String logLevel, boolean priced) {
        int modelId = jdbc.queryForObject(
            "INSERT INTO models (name) VALUES (?) RETURNING id",
            Integer.class, "m-" + SEQ.getAndIncrement());
        int providerId = jdbc.queryForObject(
            "INSERT INTO providers (name, base_url, provider_type, cloud_provider_type, auth_name, auth_format) "
            + "VALUES (?, ?, 'cloud', 'openai'::cloud_provider_type_enum, 'Authorization', 'Bearer %s') "
            + "RETURNING id",
            Integer.class, "p-" + SEQ.getAndIncrement(), upstreamBaseUrl());
        if (priced) {
            seedPrice(modelId, providerId, "billed_input_uncached", 20000);
            seedPrice(modelId, providerId, "billed_output_text", 120000);
        }

        int teamId = jdbc.queryForObject(
            "INSERT INTO teams (name, default_monthly_budget_micro_cents) "
            + "VALUES (?, 100000000) RETURNING id",
            Integer.class, "t-" + SEQ.getAndIncrement());
        int apiKeyId = jdbc.queryForObject(
            "INSERT INTO api_keys (key_value, name, team_id, log) "
            + "VALUES (?, ?, ?, ?::logging_enum) RETURNING id",
            Integer.class, "lg-" + SEQ.getAndIncrement(), "k-" + SEQ.get(), teamId, logLevel);

        GatewayKey key = new GatewayKey(apiKeyId, "lg-x", "k", ApiKeyType.developer,
            teamId, null, "test", false, null, 0, logLevel);
        GatewayDeployment deployment = new GatewayDeployment(modelId, "m", providerId, "p",
            "cloud", "openai", upstreamBaseUrl(), null,
            "Authorization", "Bearer %s", "sk-x", "BILLING", null);
        return new Fixture(modelId, providerId, key, deployment);
    }

    private String upstreamBaseUrl() {
        return "http://127.0.0.1:" + upstream.getAddress().getPort();
    }

    private void seedPrice(int modelId, int providerId, String typeName, long pricePerKUnit) {
        seedPrice(modelId, providerId, typeName, pricePerKUnit, "default");
    }

    private void seedPrice(int modelId, int providerId, String typeName,
                           long pricePerKUnit, String serviceTier) {
        jdbc.update("INSERT INTO token_types (name) VALUES (?) ON CONFLICT (name) DO NOTHING", typeName);
        jdbc.update(
            "INSERT INTO token_prices (type_id, model_id, provider_id, unit, min_context_tokens, "
            + "service_tier, valid_from, price_per_k_unit) VALUES "
            + "((SELECT id FROM token_types WHERE name = ?), ?, ?, 'token', 0, ?, "
            + "'2020-01-01T00:00:00Z'::timestamptz, ?)",
            typeName, modelId, providerId, serviceTier, pricePerKUnit);
    }

    private Long cost(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT cost_micro_cents FROM log_entry_cost WHERE log_entry_id = ?", Long.class, logEntryId);
    }

    private Map<String, Object> timings(int logEntryId) {
        return jdbc.queryForMap(
            "SELECT timestamp_request, timestamp_forwarding, timestamp_provider_call, time_at_first_token, "
            + "timestamp_provider_response, timestamp_response FROM log_entry WHERE id = ?", logEntryId);
    }

    private static Instant instant(Map<String, Object> row, String column) {
        return ((Timestamp) row.get(column)).toInstant();
    }

    private Long settledCost(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT settled_cost_micro_cents FROM log_entry WHERE id = ?", Long.class, logEntryId);
    }

    private String billingIssue(int logEntryId) {
        return jdbc.queryForObject("SELECT classification_statistics #>> '{billing,issue}' FROM log_entry WHERE id=?", String.class, logEntryId);
    }

    private String status(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT result_status::text FROM log_entry WHERE id = ?", String.class, logEntryId);
    }

    private String serviceTier(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT service_tier FROM log_entry WHERE id = ?", String.class, logEntryId);
    }

    private String privacyLevel(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT privacy_level::text FROM log_entry WHERE id = ?", String.class, logEntryId);
    }

    private String inputPayload(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT input_payload::text FROM log_entry WHERE id = ?", String.class, logEntryId);
    }

    private String responsePayload(int logEntryId) {
        return jdbc.queryForObject(
            "SELECT response_payload::text FROM log_entry WHERE id = ?", String.class, logEntryId);
    }

    private Map<String, Integer> usageTokens(int logEntryId) {
        Map<String, Integer> out = new java.util.LinkedHashMap<>();
        jdbc.query("SELECT tt.name, ut.token_count FROM usage_tokens ut "
            + "JOIN token_types tt ON tt.id = ut.type_id WHERE ut.log_entry_id = ?",
            rs -> {
                out.put(rs.getString(1), rs.getInt(2));
            }, logEntryId);
        return out;
    }
}
