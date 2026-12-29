package de.tum.cit.aet.logos.logoswebservice.configuration;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.PreparedStatement;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;

import javax.sql.DataSource;

import com.sun.net.httpserver.HttpServer;

import org.awaitility.Awaitility;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.NullSource;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatus;
import org.springframework.http.ResponseEntity;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.transaction.support.TransactionTemplate;
import org.springframework.web.client.HttpClientErrorException;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.asyncDispatch;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.header;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import static org.hamcrest.Matchers.containsString;
import static org.hamcrest.Matchers.nullValue;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.mockito.ArgumentMatchers.anyBoolean;
import static org.mockito.ArgumentMatchers.anyInt;
import static org.mockito.ArgumentMatchers.anyLong;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.ArgumentMatchers.isNull;
import static org.mockito.ArgumentMatchers.notNull;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import de.tum.cit.aet.logos.logoswebservice.configuration.service.LaneLockService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.PriceUpdaterService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.ProviderService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.ModelCapabilitiesUpdaterService;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorModelSyncClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorNotificationService;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorWorkerAdminClient;
import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;

@SpringBootTest
@AutoConfigureMockMvc
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.auth.roles.logos-admin=itg-admin",
    "logos.auth.roles.app-admin=chair-member",
    "logos.auth.sync-debounce-minutes=5"
})
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-configuration.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class ProviderControllerTest {

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired DataSource dataSource;
    @Autowired TransactionTemplate transactions;
    @Autowired ProviderService providerService;
    @Autowired LaneLockService laneLockService;
    @MockitoBean JwtDecoder jwtDecoder;
    // Mocked so the price refresh triggered by connect_model_provider does not
    // reach the live litellm catalog during tests.
    @MockitoBean PriceUpdaterService priceUpdaterService;
    // Mocked so stopCalibration/calibrateUncalibrated tests never make a real
    // outbound call to an orchestrator — only the request-body binding into
    // OrchestratorWorkerAdminClient's int/String args is under test here.
    @MockitoBean OrchestratorWorkerAdminClient workerAdminClient;
    // Mocked so tests can assert what the endpoint announces to the
    // orchestrator instead of sending nothing (no orchestrator URL in tests).
    @MockitoBean OrchestratorNotificationService orchestratorNotificationService;
    // Mocked so the status endpoint is testable without an orchestrator URL.
    @MockitoBean OrchestratorModelSyncClient modelSyncClient;
    @MockitoBean ModelCapabilitiesUpdaterService modelCapabilitiesUpdaterService;

    @Test
    void getProviders_adminReturnsAllProviders() throws Exception {
        jdbc.update("UPDATE providers SET api_key = 'stored-provider-secret' WHERE id = 6001");
        mvc.perform(post("/logosdb/get_providers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$[0].id").value(6001))
           .andExpect(jsonPath("$[0].name").value("openai-provider"))
           .andExpect(jsonPath("$[0].authentication_configured").doesNotExist())
           .andExpect(jsonPath("$[0].api_key").doesNotExist())
           .andExpect(jsonPath("$[0].api_key_hint").value("••••ret"));
    }

    @Test
    void newlyRegisteredCloudProviderIsLastEvenWhenItsIdIsLower() throws Exception {
        jdbc.update("""
            INSERT INTO providers (id, name, base_url, provider_type, cloud_provider_type, auth_name, auth_format)
            VALUES (5900, 'Example new provider', 'https://example.invalid', 'cloud', 'azure', '', '')
            """);
        mvc.perform(post("/logosdb/get_providers").with(TestJwt.logosAdmin()).contentType("application/json").content("{}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[0].id").value(6001))
            .andExpect(jsonPath("$[1].id").value(5900));
    }

    @Test
    void providerOrderAndConcurrentCloudKeyReplacementBothCommit() throws Exception {
        jdbc.update("""
            INSERT INTO providers (id, name, base_url, provider_type, auth_name, auth_format)
            VALUES (6002, 'Example second provider', 'https://example.invalid', 'cloud', '', '')
            """);
        List<Integer> expected = List.of(6001, 6002);
        List<Integer> reordered = List.of(6002, 6001);
        try (var executor = Executors.newSingleThreadExecutor()) {
            Future<?> orderChange = transactions.execute(transaction -> {
                // Hold the row at the point where key replacement has read the provider for update.
                int editorPid = jdbc.queryForObject(
                    "SELECT pg_backend_pid() FROM providers WHERE id = 6001 FOR UPDATE", Integer.class);
                var pending = executor.submit(() -> providerService.setCloudProviderOrder(expected, reordered));
                Awaitility.await().atMost(Duration.ofSeconds(10)).until(() -> jdbc.queryForObject(
                    "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))",
                    Boolean.class, editorPid));
                providerService.replaceCloudKey(6001, null, "updated-test-key", false);
                return pending;
            });
            orderChange.get(10, TimeUnit.SECONDS);
        }
        assertEquals("updated-test-key", jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
        assertEquals(reordered, jdbc.queryForList(
            "SELECT id FROM providers WHERE provider_type = 'cloud' ORDER BY cloud_routing_position", Integer.class));
    }

    @Test
    void configuredCloudOrderSelectsTheNextRequestsResourceWithinTheKeysGrants() throws Exception {
        HttpServer first = cloudResource("resource-one");
        HttpServer second = cloudResource("resource-two");
        try {
            String firstUrl = "http://127.0.0.1:" + first.getAddress().getPort();
            String secondUrl = "http://127.0.0.1:" + second.getAddress().getPort();
            jdbc.update("UPDATE providers SET base_url = ?, cloud_provider_type = 'azure' WHERE id = 6001", firstUrl);
            jdbc.update("""
                INSERT INTO providers (id, name, base_url, provider_type, cloud_provider_type, auth_name, auth_format)
                VALUES (6002, 'Example second resource', ?, 'cloud', 'azure', '', '')
                """, secondUrl);
            jdbc.update("UPDATE model_provider SET endpoint = ? WHERE provider_id = 6001",
                firstUrl + "/openai/deployments/example-chat-one/responses");
            jdbc.update("INSERT INTO model_provider (provider_id, model_id, endpoint) VALUES (6002, 5001, ?), (6002, 5002, ?)",
                secondUrl + "/openai/deployments/example-chat-two/responses",
                secondUrl + "/openai/deployments/example-image/images/generations");
            jdbc.update("""
                UPDATE teams SET default_cloud_rpm_limit = 0, default_cloud_tpm_limit = 0,
                    default_monthly_budget_micro_cents = 100000000
                WHERE id = 2001
                """);
            jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (2001, 6001), (2001, 6002)");
            jdbc.update("INSERT INTO team_model_permissions (team_id, model_id) VALUES (2001, 5001), (2001, 5002)");
            jdbc.update("UPDATE models SET name = 'example-image' WHERE id = 5002");
            String endpoint = "/logosdb/providers/cloud-order";
            String swap = "{\"expected_provider_ids\":[6001,6002],\"provider_ids\":[6002,6001]}";
            var changeOrder = put(endpoint).contentType("application/json").content(swap);

            assertEquals("resource-one:", imageToolReply());
            mvc.perform(changeOrder.with(TestJwt.adminUser())).andExpect(status().isForbidden());
            mvc.perform(changeOrder.with(TestJwt.logosAdmin())).andExpect(status().isNoContent());
            assertEquals("resource-two:example-image", imageToolReply());
            mvc.perform(post("/logosdb/get_providers").with(TestJwt.logosAdmin()).contentType("application/json").content("{}"))
                .andExpect(jsonPath("$[0].id").value(6002)).andExpect(jsonPath("$[1].id").value(6001));
            mvc.perform(changeOrder.with(TestJwt.logosAdmin())).andExpect(status().isConflict());
            mvc.perform(put(endpoint).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"expected_provider_ids\":[6002,6001],\"provider_ids\":[6001,6001]}"))
                .andExpect(status().isBadRequest());

            jdbc.update("DELETE FROM team_provider_permissions WHERE team_id = 2001 AND provider_id = 6001");
            mvc.perform(put(endpoint).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"expected_provider_ids\":[6002,6001],\"provider_ids\":[6001,6002]}"))
                .andExpect(status().isNoContent());
            assertEquals("resource-two:example-image", imageToolReply());

            jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (2001, 6001)");
            jdbc.update("UPDATE providers SET privacy_level = 'CLOUD_IN_EU_BY_US_PROVIDER', eu_processing_verified = (id = 6002)");
            jdbc.update("UPDATE teams SET privacy_scope = 'EU' WHERE id = 2001");
            assertEquals("resource-two:example-image", imageToolReply());
        } finally {
            first.stop(0);
            second.stop(0);
        }
    }

    private static HttpServer cloudResource(String name) throws IOException {
        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/openai/responses", exchange -> {
            String image = exchange.getRequestHeaders().getFirst("x-ms-oai-image-generation-deployment");
            byte[] body = ("{\"marker\":\"" + name + ":" + (image == null ? "" : image) + "\"}").getBytes(StandardCharsets.UTF_8);
            exchange.getResponseHeaders().set("Content-Type", "application/json");
            exchange.sendResponseHeaders(200, body.length);
            exchange.getResponseBody().write(body);
            exchange.close();
        });
        server.start();
        return server;
    }

    private String imageToolReply() throws Exception {
        var request = mvc.perform(post("/v1/responses").header("Authorization", "Bearer dev-key-1")
            .contentType("application/json").content("""
                {"model":"gpt-4","input":"Draw a circle","tools":[{"type":"image_generation","model":"example-image"}],
                 "tool_choice":{"type":"image_generation"}}
                """)).andReturn();
        String body = mvc.perform(asyncDispatch(request)).andExpect(status().isOk())
            .andReturn().getResponse().getContentAsString();
        return new com.fasterxml.jackson.databind.ObjectMapper().readTree(body).get("marker").asText();
    }

    @ParameterizedTest
    @ValueSource(strings = {"a", "ab", "abc", "🙂bc"})
    void shortKeysHaveNoVisibleSuffix(String key) throws Exception {
        jdbc.update("UPDATE providers SET api_key = ? WHERE id = 6001", key);
        mvc.perform(post("/logosdb/get_providers").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
           .andExpect(jsonPath("$[0].api_key_hint").value("••••"));
    }

    @Test
    void maskedSuffixKeepsTheLastThreeUnicodeCodePoints() throws Exception {
        jdbc.update("UPDATE providers SET api_key = ? WHERE id = 6001", "synthetic-a🙂z");
        mvc.perform(post("/logosdb/get_providers").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
           .andExpect(jsonPath("$[0].api_key_hint").value("••••a🙂z"));
    }

    @Test
    void rotateWorkerKeyRequiresWorkerAndAdminAndReplacesTheAuthenticationKey() throws Exception {
        String url = "/logosdb/providers/6001/rotate_worker_key";
        mvc.perform(post(url).with(TestJwt.logosAdmin())).andExpect(status().isBadRequest());
        jdbc.update("UPDATE providers SET provider_type = 'logosnode', api_key = 'synthetic-old' WHERE id = 6001");
        mvc.perform(post(url).with(TestJwt.adminUser())).andExpect(status().isForbidden());
        String body = mvc.perform(post(url).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(header().string("Cache-Control", containsString("no-store")))
            .andExpect(jsonPath("$.api_key").value(org.hamcrest.Matchers.matchesPattern("[A-Za-z0-9_-]{64}")))
            .andReturn().getResponse().getContentAsString();
        String replacement = new com.fasterxml.jackson.databind.ObjectMapper().readTree(body).get("api_key").asText();
        assertEquals(replacement, jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
        mvc.perform(post("/logosdb/get_providers").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
           .andExpect(jsonPath("$[0].api_key").doesNotExist())
           .andExpect(jsonPath("$[0].api_key_hint").value("••••" + replacement.substring(replacement.length() - 3)));
    }

    @Test
    void cloudKeysSurviveUnrelatedEditsAndAcceptReplacements() throws Exception {
        jdbc.update("UPDATE providers SET api_key = 'synthetic-original' WHERE id = 6001");
        jdbc.update("UPDATE model_provider SET api_key = 'synthetic-override' WHERE id = 7001");
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"provider_name\":\"renamed\"}"))
           .andExpect(status().isOk());
        mvc.perform(post("/logosdb/connect_model_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"provider_id\":6001,\"model_id\":5001,\"endpoint\":\"/new\"}"))
           .andExpect(status().isOk());
        assertEquals("synthetic-original", jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
        assertEquals("synthetic-override", jdbc.queryForObject("SELECT api_key FROM model_provider WHERE id = 7001", String.class));
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"provider_id\":6001,\"api_key\":\"synthetic-replacement\"}"))
           .andExpect(status().isOk()).andExpect(jsonPath("$.api_key").doesNotExist());
        assertEquals("synthetic-replacement", jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
    }

    @Test
    void rotationChangesOnlyTheSelectedCloudCredential() throws Exception {
        String url = "/logosdb/providers/6001/replace_cloud_key";
        String body = "{\"api_key\":\"synthetic-model-new\",\"model_id\":5001}";
        mvc.perform(post(url).with(TestJwt.adminUser()).contentType("application/json").content(body))
           .andExpect(status().isForbidden());
        mvc.perform(post(url).with(TestJwt.logosAdmin()).contentType("application/json").content(body))
           .andExpect(status().isOk()).andExpect(jsonPath("$.api_key_hint").value("••••new"))
           .andExpect(jsonPath("$.api_key").doesNotExist());
        assertNull(jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
        mvc.perform(post(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"api_key\":\"synthetic-provider-old\"}"))
           .andExpect(status().isOk()).andExpect(jsonPath("$.api_key_hint").value("••••old"));
        assertEquals("synthetic-provider-old", jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
        assertEquals("synthetic-model-new", jdbc.queryForObject("SELECT api_key FROM model_provider WHERE id = 7001", String.class));
        mvc.perform(post(url).with(TestJwt.logosAdmin()).contentType("application/json").content("{}"))
           .andExpect(status().isBadRequest());
    }

    @Test
    void explicitRemovalRestoresProviderInheritanceOrUnauthenticatedAccess() throws Exception {
        String url = "/logosdb/providers/6001/replace_cloud_key";
        jdbc.update("UPDATE providers SET api_key = 'synthetic-default' WHERE id = 6001");
        jdbc.update("UPDATE model_provider SET api_key = 'synthetic-override' WHERE id = 7001");
        mvc.perform(post(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"clear\":true,\"api_key\":\"ambiguous\"}")).andExpect(status().isBadRequest());
        mvc.perform(post(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"clear\":true,\"model_id\":5001}")).andExpect(status().isOk())
           .andExpect(jsonPath("$.api_key_hint").value(nullValue()));
        assertNull(jdbc.queryForObject("SELECT api_key FROM model_provider WHERE id = 7001", String.class));
        assertEquals("synthetic-default", jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
        mvc.perform(post(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"clear\":true}")).andExpect(status().isOk());
        assertNull(jdbc.queryForObject("SELECT api_key FROM providers WHERE id = 6001", String.class));
    }

    @Test
    void getProviders_requiresAuthentication() throws Exception {
        mvc.perform(post("/logosdb/get_providers")
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isUnauthorized());
    }

    @Test
    void getProviders_hidesCredentialsFromAuthorizedTeamMembers() throws Exception {
        jdbc.update("UPDATE providers SET api_key = 'stored-provider-secret' WHERE id = 6001");
        jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (2001, 6001)");

        mvc.perform(post("/logosdb/get_providers")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0].id").value(6001))
           .andExpect(jsonPath("$[0].authentication_configured").doesNotExist())
           .andExpect(jsonPath("$[0].api_key").doesNotExist());
    }

    @Test
    void addProvider_requiresLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/add_provider")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_name\":\"x\",\"base_url\":\"http://x\",\"provider_type\":\"cloud\",\"privacy_level\":\"LOCAL\",\"auth_name\":\"Auth\",\"auth_format\":\"Bearer {}\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void addProvider_logosAdminCreatesProvider() throws Exception {
        mvc.perform(post("/logosdb/add_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_name\":\"new-provider\",\"base_url\":\"http://example.com\","
                    + "\"provider_type\":\"cloud\",\"privacy_level\":\"LOCAL\","
                    + "\"auth_name\":\"Authorization\",\"auth_format\":\"Bearer {}\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Created Provider."))
           .andExpect(jsonPath("$['provider-id']").isNumber());
        assertNull(jdbc.queryForObject(
            "SELECT parallel_capacity FROM providers WHERE name = 'new-provider'", Integer.class));
    }

    @Test
    void addProvider_logosnodeWaitsForProvisioningWhenKeyIsAbsent() throws Exception {
        mvc.perform(post("/logosdb/add_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_name\":\"local-node\",\"base_url\":\"http://example.com\","
                    + "\"provider_type\":\"logosnode\",\"privacy_level\":\"LOCAL\","
                    + "\"auth_name\":\"\",\"auth_format\":\"{}\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Created Provider."))
           .andExpect(jsonPath("$.api_key").doesNotExist());
        assertNull(jdbc.queryForObject(
            "SELECT api_key FROM providers WHERE name = 'local-node'", String.class));
    }

    @Test
    void reservedWorkerCanBeCreatedAndDoesNotLoseReservationOnUnrelatedEdits() throws Exception {
        mvc.perform(post("/logosdb/add_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"provider_name":"reserved-worker","provider_type":"logosnode","privacy_level":"LOCAL","reserved":true}
                    """)).andExpect(status().isOk());
        Integer id = jdbc.queryForObject("SELECT id FROM providers WHERE name = 'reserved-worker'", Integer.class);
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"provider_id\":" + id + ",\"provider_name\":\"renamed-worker\"}"))
            .andExpect(status().isOk());
        mvc.perform(post("/logosdb/get_providers").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[?(@.name=='renamed-worker')].reserved").value(true));
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"provider_id\":" + id + ",\"reserved\":false}"))
            .andExpect(status().isOk());
        assertEquals(false, jdbc.queryForObject("SELECT reserved FROM providers WHERE id = ?", Boolean.class, id));
    }

    @Test
    void cloudProviderRejectsReservedSetting() throws Exception {
        mvc.perform(post("/logosdb/add_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"provider_name":"reserved-cloud","provider_type":"cloud","privacy_level":"CLOUD_NOT_IN_EU_BY_US_PROVIDER","reserved":true}
                    """)).andExpect(status().isBadRequest())
            .andExpect(jsonPath("$.error").value(containsString("Only local worker providers")));
    }

    @Test
    void addProvider_logosnodeKeepsExplicitlyProvidedKeyPrivate() throws Exception {
        mvc.perform(post("/logosdb/add_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_name\":\"local-node-2\",\"base_url\":\"http://example.com\","
                    + "\"provider_type\":\"logosnode\",\"privacy_level\":\"LOCAL\","
                    + "\"auth_name\":\"\",\"auth_format\":\"{}\",\"api_key\":\"my-shared-key\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.api_key").doesNotExist());
    }

    @Test
    void addProvider_cloudDoesNotGenerateApiKey() throws Exception {
        mvc.perform(post("/logosdb/add_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_name\":\"cloud-p\",\"base_url\":\"http://example.com\","
                    + "\"provider_type\":\"cloud\",\"privacy_level\":\"CLOUD_IN_EU_BY_US_PROVIDER\","
                    + "\"auth_name\":\"Authorization\",\"auth_format\":\"Bearer {}\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.api_key").doesNotExist());
    }

    @Test
    void addProvider_rejectsDroppedOllamaType() throws Exception {
        mvc.perform(post("/logosdb/add_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_name\":\"ollama-provider\",\"base_url\":\"http://example.com\","
                    + "\"provider_type\":\"ollama\",\"privacy_level\":\"LOCAL\","
                    + "\"auth_name\":\"Authorization\",\"auth_format\":\"Bearer {}\"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value(containsString("no longer supported")));
    }

    @Test
    void updateProvider_updatesName() throws Exception {
        mvc.perform(post("/logosdb/update_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"provider_name\":\"renamed-provider\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Updated Provider."));
    }

    @Test
    void changingTheEndpointRequiresNewEuProcessingConfirmation() throws Exception {
        String verified = "SELECT eu_processing_verified FROM providers WHERE id = 6001";
        String confirmation = """
            {"provider_id":6001,"base_url":"https://eu.example.test","privacy_level":"CLOUD_IN_EU_BY_US_PROVIDER",
             "eu_processing_verified":true}
            """;
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.adminUser())
                .contentType("application/json").content(confirmation))
           .andExpect(status().isForbidden());
        assertEquals(false, jdbc.queryForObject(verified, Boolean.class));
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.logosAdmin())
                .contentType("application/json").content(confirmation))
           .andExpect(status().isOk());
        assertEquals(true, jdbc.queryForObject(verified, Boolean.class));
        mvc.perform(post("/logosdb/update_provider").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"provider_id":6001,"base_url":"https://global.example.test"}
                    """))
           .andExpect(status().isOk());
        assertEquals(false, jdbc.queryForObject(verified, Boolean.class));
    }

    @ParameterizedTest
    @NullSource
    @ValueSource(ints = {20, 200, 900})
    void updateProvider_preservesOptionalCloudCapacity(Integer capacity) throws Exception {
        jdbc.update("UPDATE providers SET parallel_capacity = ? WHERE id = 6001", capacity);
        mvc.perform(post("/logosdb/update_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"provider_name\":\"renamed-provider\"}"))
           .andExpect(status().isOk());
        assertEquals(capacity, jdbc.queryForObject(
            "SELECT parallel_capacity FROM providers WHERE id = 6001", Integer.class));
    }

    @Test
    void deleteProvider_requiresLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/delete_provider")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void deleteProvider_logosAdminCanDelete() throws Exception {
        mvc.perform(post("/logosdb/delete_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Deleted Provider."));
    }

    @Test
    void deleteProvider_refusedWhileABatchStillRunsOrOwesItsSettlement() throws Exception {
        // The upstream job outlives the providers table: cascading the
        // ownership row away would make it unreachable and its spend
        // unbillable, so the deletion is refused until it is settled.
        jdbc.update(
            "INSERT INTO batch_objects (kind, upstream_id, provider_id, team_id, execution, status, created_at, updated_at) "
                + "VALUES ('batch', 'batch_delete_guard', 6001, 2001, 'provider', 'in_progress', now(), now())");
        try {
            mvc.perform(post("/logosdb/delete_provider")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"provider_id\":6001}"))
               .andExpect(status().isConflict())
               .andExpect(jsonPath("$.detail").value(containsString("not yet settled")));
        } finally {
            jdbc.update("DELETE FROM batch_objects WHERE upstream_id = 'batch_delete_guard'");
        }
    }

    @Test
    void deleteProvider_allowedOnceTheBatchesAreSettled() throws Exception {
        // A terminal, metered batch is safe to cascade away with the
        // provider: nothing runs on it any more and its spend is booked.
        jdbc.update(
            "INSERT INTO batch_objects (kind, upstream_id, provider_id, team_id, execution, status, settled_at, created_at, updated_at) "
                + "VALUES ('batch', 'batch_delete_settled', 6001, 2001, 'provider', 'completed', now(), now(), now())");
        try {
            mvc.perform(post("/logosdb/delete_provider")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"provider_id\":6001}"))
               .andExpect(status().isOk())
               .andExpect(jsonPath("$.result").value("Deleted Provider."));
        } finally {
            // The cascade removed the settled row with the provider, so this
            // only covers a failed run where the provider still exists.
            jdbc.update("DELETE FROM batch_objects WHERE upstream_id = 'batch_delete_settled'");
        }
    }

    @Test
    void deleteProvider_serializesWithAConcurrentBatchRegistration() throws Exception {
        // The count alone has a window: a registration could commit its
        // unsettled batch after the count returns zero and before the delete,
        // and the cascade would then erase its row while the upstream job
        // keeps running. The provider row lock closes the window — the
        // registration's FK check waits on the delete, and once the
        // registration is committed the count sees it and refuses.
        CountDownLatch registrationInFlight = new CountDownLatch(1);
        Thread inserter = new Thread(() -> {
            try (Connection conn = dataSource.getConnection()) {
                conn.setAutoCommit(false);
                try (PreparedStatement ps = conn.prepareStatement(
                    "INSERT INTO batch_objects (kind, upstream_id, provider_id, team_id, execution, status, created_at, updated_at) "
                        + "VALUES ('batch', 'batch_delete_race', 6001, 2001, 'provider', 'validating', now(), now())")) {
                    ps.executeUpdate();
                }
                registrationInFlight.countDown();
                // Hold the FK lock while the delete is in flight; only then
                // commit, so the delete is forced to wait and see the batch.
                Thread.sleep(1500);
                conn.commit();
            } catch (Exception ignored) {
                // The thread must not kill the test on the way down.
            }
        });
        inserter.start();
        assertTrue(registrationInFlight.await(10, TimeUnit.SECONDS), "the concurrent registration did not start");
        try {
            mvc.perform(post("/logosdb/delete_provider")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"provider_id\":6001}"))
               .andExpect(status().isConflict());
            // The provider survived with its batch: the ownership row (and
            // with it the billing state) is intact.
            assertEquals(1, jdbc.queryForObject(
                "SELECT count(*) FROM batch_objects WHERE upstream_id = 'batch_delete_race'", Integer.class));
        } finally {
            inserter.join(15_000);
            jdbc.update("DELETE FROM batch_objects WHERE upstream_id = 'batch_delete_race'");
        }
    }

    @Test
    void connectModelProvider_createsLink() throws Exception {
        mvc.perform(post("/logosdb/connect_model_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model_id\":5002}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").isString());
    }

    @Test
    void connectModelProvider_refreshesPricesForTheLinkedModel() throws Exception {
        mvc.perform(post("/logosdb/connect_model_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model_id\":5002}"))
           .andExpect(status().isOk());

        // Without this refresh a freshly linked cloud model kept reporting a
        // cost of zero until the next daily full refresh.
        verify(priceUpdaterService).updatePricesForModelAsync(5002);
        verify(modelCapabilitiesUpdaterService).updateCapabilitiesForModelAsync(5002, "gpt-3.5");
    }

    @Test
    void disconnectModelProvider_removesLink() throws Exception {
        mvc.perform(post("/logosdb/disconnect_model_provider")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model_id\":5001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Disconnected model from provider."));
    }

    @Test
    void getProviderModels_returnsModels() throws Exception {
        jdbc.update("UPDATE model_provider SET api_key = 'stored-model-secret' WHERE id = 7001");
        mvc.perform(post("/logosdb/get_provider_models")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$[0].model_id").value(5001))
           .andExpect(jsonPath("$[0].authentication_configured").doesNotExist())
           .andExpect(jsonPath("$[0].api_key").doesNotExist())
           .andExpect(jsonPath("$[0].api_key_hint").value("••••ret"));
    }

    @Test
    void getProviderModels_reportsBatchSupportPerDeployment() throws Exception {
        mvc.perform(post("/logosdb/get_provider_models")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0].batch_support").value("unknown"))
           .andExpect(jsonPath("$[0].batch_deployment").doesNotExist());

        jdbc.update("""
            INSERT INTO provider_model_batch_eligibility
                (provider_id, model_id, eligible, detail, batch_deployment, source)
            VALUES (6001, 5001, true, 'accepted', 'gpt-41-batch', 'probe')
            """);
        mvc.perform(post("/logosdb/get_provider_models")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0].batch_support").value("supported"))
           .andExpect(jsonPath("$[0].batch_deployment").value("gpt-41-batch"))
           .andExpect(jsonPath("$[0].batch_source").value("probe"))
           .andExpect(jsonPath("$[0].batch_checked_at").isString());

        jdbc.update("""
            UPDATE provider_model_batch_eligibility
            SET eligible = false, source = 'refusal', detail = 'SKU GlobalStandard'
            WHERE provider_id = 6001 AND model_id = 5001
            """);
        mvc.perform(post("/logosdb/get_provider_models")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0].batch_support").value("unsupported"))
           .andExpect(jsonPath("$[0].batch_deployment").doesNotExist())
           .andExpect(jsonPath("$[0].batch_detail").value("SKU GlobalStandard"));
    }

    @Test
    void getProviderModels_requiresAuthentication() throws Exception {
        mvc.perform(post("/logosdb/get_provider_models")
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isUnauthorized());
    }

    @Test
    void getProviderModels_requiresAccessToTheRequestedProvider() throws Exception {
        mvc.perform(post("/logosdb/get_provider_models")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void getProviderModels_hidesCredentialsFromAuthorizedTeamMembers() throws Exception {
        jdbc.update("UPDATE model_provider SET api_key = 'stored-model-secret' WHERE id = 7001");
        jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (2001, 6001)");

        mvc.perform(post("/logosdb/get_provider_models")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0].model_id").value(5001))
           .andExpect(jsonPath("$[0].authentication_configured").doesNotExist())
           .andExpect(jsonPath("$[0].api_key").doesNotExist());
    }

    @Test
    void getGeneralProviderStats_returnsCount() throws Exception {
        mvc.perform(post("/logosdb/get_general_provider_stats")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.totalProviders").isNumber());
    }

    @Test
    void refreshModels_requiresLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/refresh_models")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isForbidden());
        verify(orchestratorNotificationService, never()).notifyRefresh(anyBoolean(), anyBoolean());
    }

    @Test
    void refreshModels_triggersCloudModelSync() throws Exception {
        when(orchestratorNotificationService.sendRefreshSync(false, true)).thenReturn(true);

        mvc.perform(post("/logosdb/refresh_models")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Model refresh triggered."));

        // syncCloudModels must be true: a plain pipeline refresh would leave
        // the upstream listings unread until the next 15-minute interval.
        verify(orchestratorNotificationService).sendRefreshSync(false, true);
    }

    @Test
    void refreshModels_reports503WhenTheOrchestratorCouldNotBeReached() throws Exception {
        // The mock's default false: the pass was never handed over, so a 200
        // would leave the UI polling a completion status that can never come.
        mvc.perform(post("/logosdb/refresh_models")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isServiceUnavailable())
           .andExpect(jsonPath("$.error").value(containsString("orchestrator")));
    }

    @Test
    void modelSyncStatus_requiresLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/model_sync_status")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void modelSyncStatus_reportsTheOrchestratorState() throws Exception {
        when(modelSyncClient.isSyncRunning()).thenReturn(true);

        mvc.perform(post("/logosdb/model_sync_status")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.running").value(true));
    }

    @Test
    void modelSyncStatus_reportsExplicitIdle() throws Exception {
        when(modelSyncClient.isSyncRunning()).thenReturn(false);

        mvc.perform(post("/logosdb/model_sync_status")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.running").value(false));
    }

    @Test
    void modelSyncStatus_reportsUnknownWhenTheStatusCouldNotBeRead() throws Exception {
        // null: the orchestrator did not answer. The UI settles an accepted
        // refresh only on an explicit false, so the endpoint has to be able
        // to express "unknown" — collapsing it to false would end the wait
        // on a transient failure.
        when(modelSyncClient.isSyncRunning()).thenReturn(null);

        mvc.perform(post("/logosdb/model_sync_status")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.running", nullValue()));
    }

    @Test
    void addLane_rejectsNonAdmin() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/add")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane\":{\"model\":\"llama3\"}}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void addLane_requiresProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/add")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane are required"));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/add")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"lane\":{\"model\":\"llama3\"}}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane are required"));
    }

    @Test
    void addLane_returnsTheAcceptedLoadId() throws Exception {
        when(workerAdminClient.addLane(6001, Map.of("model", "org/a")))
            .thenReturn(ResponseEntity.accepted().body(Map.of("status", "accepted", "load_id", "attempt-2")));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/add")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane\":{\"model\":\"org/a\"}}"))
           .andExpect(status().isAccepted())
           .andExpect(jsonPath("$.load_id").value("attempt-2"));
    }

    @ParameterizedTest
    @NullSource
    @ValueSource(strings = "attempt-2")
    void laneLoadStatus_forwardsTheOptionalLoadId(String loadId) throws Exception {
        when(workerAdminClient.getLaneLoadStatus(6001, "org/a", loadId))
            .thenReturn(ResponseEntity.ok(Map.of("status", "running")));

        var request = post("/logosdb/providers/logosnode/lanes/load_status")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}");
        if (loadId != null) {
            request.queryParam("load_id", loadId);
        }
        mvc.perform(request)
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.status").value("running"));
    }

    @Test
    void sleepLane_rejectsNonAdmin() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/sleep")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void sleepLane_requiresProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/sleep")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/sleep")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));
    }

    @Test
    void wakeLane_rejectsNonAdmin() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/wake")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void wakeLane_requiresProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/wake")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/wake")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));
    }

    @Test
    void drainLane_rejectsNonAdmin() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/drain")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void drainLane_requiresProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/drain")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/drain")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));
    }

    @Test
    void drainLane_forwardsSnakeCaseBodyToWorkerAdminClient() throws Exception {
        when(workerAdminClient.drainLane(6001, "planner-Qwen_Qwen3.8-27B"))
            .thenReturn(ResponseEntity.ok(Map.of("status", "slept")));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/drain")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"planner-Qwen_Qwen3.8-27B\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.status").value("slept"));

        verify(workerAdminClient).drainLane(6001, "planner-Qwen_Qwen3.8-27B");
    }

    @Test
    void restartLane_rejectsNonAdmin() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/restart")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void restartLane_requiresProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/restart")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));
    }

    @Test
    void restartLane_forwardsTheLaneToWorkerAdminClient() throws Exception {
        when(workerAdminClient.restartLane(6001, "lane-1"))
            .thenReturn(ResponseEntity.ok(Map.of("restarted", true)));

        mvc.perform(post("/logosdb/providers/logosnode/lanes/restart")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.restarted").value(true));

        verify(workerAdminClient).restartLane(6001, "lane-1");
    }

    @Test
    void stopCalibration_bindsSnakeCaseProviderIdFromRequestBody() throws Exception {
        // StopCalibrationRequestDTO.providerId() must actually be populated
        // from the UI's snake_case "provider_id" body — a prior review
        // thread questioned whether the app's custom ObjectMapper bean
        // (JacksonConfig) still honours spring.jackson.property-naming-
        // strategy=SNAKE_CASE. Asserting the int reaching
        // OrchestratorWorkerAdminClient proves the binding, independent of
        // internal Spring wiring details.
        when(workerAdminClient.stopCalibration(6001))
            .thenReturn(ResponseEntity.ok(Map.of("was_active", false)));

        mvc.perform(post("/logosdb/providers/logosnode/stop_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.was_active").value(false));

        verify(workerAdminClient).stopCalibration(eq(6001));
    }

    @Test
    void calibrateUncalibrated_passesTheModelOfTheRequest() throws Exception {
        when(workerAdminClient.calibrateUncalibrated(6001, "org/a"))
            .thenReturn(ResponseEntity.ok(Map.of("count", 1)));

        mvc.perform(post("/logosdb/providers/logosnode/calibrate_uncalibrated")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.count").value(1));

        verify(workerAdminClient).calibrateUncalibrated(eq(6001), eq("org/a"));
    }

    private int clearedVerdictAudits() {
        return jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'provider.calibration_verdict_cleared' AND target_id = '6001'",
            Integer.class);
    }

    @Test
    void retryCalibration_passesProviderAndModelAndRecordsTheClearedVerdict() throws Exception {
        when(workerAdminClient.retryCalibration(6001, "org/a")).thenReturn(ResponseEntity.ok(
            Map.of("count", 1, "models", java.util.List.of("org/a"), "verdict_cleared", true)));
        int before = clearedVerdictAudits();

        mvc.perform(post("/logosdb/node_config/retry_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.count").value(1));

        verify(workerAdminClient).retryCalibration(eq(6001), eq("org/a"));
        org.assertj.core.api.Assertions.assertThat(clearedVerdictAudits()).isEqualTo(before + 1);
    }

    @Test
    void retryCalibration_recordsAVerdictClearedBeforeTheOrchestratorRefused() throws Exception {
        when(workerAdminClient.retryCalibration(6001, "org/a")).thenThrow(
            org.springframework.web.client.HttpClientErrorException.create(
                org.springframework.http.HttpStatus.CONFLICT, "Conflict", null,
                "{\"error\":\"A calibration is already running\",\"verdict_cleared\":true}".getBytes(), null));
        int before = clearedVerdictAudits();

        mvc.perform(post("/logosdb/node_config/retry_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.verdict_cleared").value(true));

        org.assertj.core.api.Assertions.assertThat(clearedVerdictAudits()).isEqualTo(before + 1);
    }

    @Test
    void retryCalibration_passesTheOrchestratorsRefusalThroughWithoutAnAuditEntry() throws Exception {
        when(workerAdminClient.retryCalibration(6001, "org/a")).thenThrow(
            org.springframework.web.client.HttpClientErrorException.create(
                org.springframework.http.HttpStatus.NOT_FOUND, "Not Found", null,
                "{\"error\":\"org/a is not marked unsupported on this worker\"}".getBytes(), null));
        int before = clearedVerdictAudits();

        mvc.perform(post("/logosdb/node_config/retry_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isNotFound())
           .andExpect(jsonPath("$.error").value("org/a is not marked unsupported on this worker"));

        org.assertj.core.api.Assertions.assertThat(clearedVerdictAudits()).isEqualTo(before);
    }

    @Test
    void retryCalibration_requiresAModelAndAnAdmin() throws Exception {
        mvc.perform(post("/logosdb/node_config/retry_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest());
        mvc.perform(post("/logosdb/node_config/retry_calibration")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void calibrateUncalibrated_withoutAModelCalibratesEverything() throws Exception {
        when(workerAdminClient.calibrateUncalibrated(eq(6001), org.mockito.ArgumentMatchers.isNull()))
            .thenReturn(ResponseEntity.ok(Map.of("count", 2)));

        mvc.perform(post("/logosdb/providers/logosnode/calibrate_uncalibrated")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.count").value(2));
    }

    @Test
    void stopCalibration_requiresProviderId() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/stop_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id is required"));
    }

    // ------------------------------------------------------------ node configuration

    @Test
    void nodeConfigGet_bindsTheProviderAndPassesTheAnswerThrough() throws Exception {
        when(workerAdminClient.getNodeConfig(6001))
            .thenReturn(ResponseEntity.ok(Map.of("provider_id", 6001, "revision", 4)));

        mvc.perform(post("/logosdb/node_config/get")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.revision").value(4));

        verify(workerAdminClient).getNodeConfig(eq(6001));
    }

    @Test
    void nodeConfigInsights_bindsTheProvider() throws Exception {
        when(workerAdminClient.nodeConfigInsights(6001))
            .thenReturn(ResponseEntity.ok(Map.of("provider_id", 6001)));

        mvc.perform(post("/logosdb/node_config/insights")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.provider_id").value(6001));
    }

    @Test
    void nodeConfigReplace_sendsTheListTheRevisionAndTheTokensUser() throws Exception {
        Integer adminId = jdbc.queryForObject("SELECT id FROM users WHERE username = 'logosadmin'", Integer.class);
        when(workerAdminClient.replaceNodeConfig(anyInt(), any(), anyInt(), any()))
            .thenReturn(ResponseEntity.ok(Map.of("config_revision", 5)));

        mvc.perform(post("/logosdb/node_config/replace")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"expected_revision\":4,\"entries\":["
                    + "{\"model_name\":\"org/a\",\"capability\":{\"tensor_parallel_size\":2},\"overrides\":{}}]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.config_revision").value(5));

        verify(workerAdminClient).replaceNodeConfig(
            eq(6001), eq(adminId), eq(4),
            eq(java.util.List.of(Map.of("model_name", "org/a", "capability", Map.of("tensor_parallel_size", 2),
                "overrides", Map.of()))));
    }

    @Test
    void nodeConfigShares_bindsTheProviderAndTheModel() throws Exception {
        when(workerAdminClient.nodeConfigShares(6001, "org/a"))
            .thenReturn(ResponseEntity.ok(Map.of("proven", true, "nodes", java.util.List.of())));

        mvc.perform(post("/logosdb/node_config/shares")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.proven").value(true));
    }

    @Test
    void nodeConfigShareAdd_sendsTheTargetsAndTheTokensUser() throws Exception {
        Integer adminId = jdbc.queryForObject("SELECT id FROM users WHERE username = 'logosadmin'", Integer.class);
        when(workerAdminClient.nodeConfigShareAdd(anyInt(), any(), any(), any()))
            .thenReturn(ResponseEntity.ok(Map.of("results", java.util.List.of())));

        mvc.perform(post("/logosdb/node_config/share_add")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\",\"targets\":[6002,6003]}"))
           .andExpect(status().isOk());

        verify(workerAdminClient).nodeConfigShareAdd(eq(6001), eq(adminId), eq("org/a"), eq(java.util.List.of(6002, 6003)));
    }

    @Test
    void nodeConfigShareRemove_sendsTheTarget() throws Exception {
        Integer adminId = jdbc.queryForObject("SELECT id FROM users WHERE username = 'logosadmin'", Integer.class);
        when(workerAdminClient.nodeConfigShareRemove(anyInt(), any(), any(), anyInt(), anyBoolean()))
            .thenReturn(ResponseEntity.ok(Map.of("target", 6002)));

        mvc.perform(post("/logosdb/node_config/share_remove")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\",\"target\":6002,\"disconnect\":true}"))
           .andExpect(status().isOk());

        verify(workerAdminClient).nodeConfigShareRemove(eq(6001), eq(adminId), eq("org/a"), eq(6002), eq(true));
    }

    @Test
    void nodeConfigShareApply_sendsTheModelAndTheTokensUser() throws Exception {
        Integer adminId = jdbc.queryForObject("SELECT id FROM users WHERE username = 'logosadmin'", Integer.class);
        when(workerAdminClient.nodeConfigShareApply(anyInt(), any(), any()))
            .thenReturn(ResponseEntity.ok(Map.of("results", java.util.List.of())));

        mvc.perform(post("/logosdb/node_config/share_apply")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isOk());

        verify(workerAdminClient).nodeConfigShareApply(eq(6001), eq(adminId), eq("org/a"));
    }

    @Test
    void nodeConfigShare_refusesARequestWithoutItsFieldsAndForANonAdmin() throws Exception {
        mvc.perform(post("/logosdb/node_config/shares").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest());
        mvc.perform(post("/logosdb/node_config/share_add").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"model\":\"org/a\",\"targets\":[]}"))
           .andExpect(status().isBadRequest());
        mvc.perform(post("/logosdb/node_config/share_remove").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"model\":\"org/a\"}"))
           .andExpect(status().isBadRequest());
        mvc.perform(post("/logosdb/node_config/share_add").with(TestJwt.testUser())
                .contentType("application/json").content("{\"provider_id\":6001,\"model\":\"org/a\",\"targets\":[6002]}"))
           .andExpect(status().isForbidden());

        verify(workerAdminClient, never()).nodeConfigShares(anyInt(), any());
        verify(workerAdminClient, never()).nodeConfigShareAdd(anyInt(), any(), any(), any());
        verify(workerAdminClient, never()).nodeConfigShareRemove(anyInt(), any(), any(), anyInt(), anyBoolean());
    }

    // ------------------------------------------------------------ node settings

    @Test
    void nodeSettingsGet_bindsTheProviderAndPassesTheAnswerThrough() throws Exception {
        when(workerAdminClient.getNodeSettings(6001))
            .thenReturn(ResponseEntity.ok(Map.of("provider_id", 6001, "revision", 2)));

        mvc.perform(post("/logosdb/node_settings/get")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.revision").value(2));

        verify(workerAdminClient).getNodeSettings(eq(6001));
    }

    @Test
    void nodeSettingsReplace_sendsTheSettingsTheRevisionAndTheTokensUser() throws Exception {
        Integer adminId = jdbc.queryForObject("SELECT id FROM users WHERE username = 'logosadmin'", Integer.class);
        when(workerAdminClient.replaceNodeSettings(anyInt(), any(), anyInt(), any()))
            .thenReturn(ResponseEntity.ok(Map.of("settings_revision", 3)));

        mvc.perform(post("/logosdb/node_settings/replace")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"expected_revision\":2,\"settings\":{\"gpu_devices\":\"0\"}}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.settings_revision").value(3));

        verify(workerAdminClient).replaceNodeSettings(eq(6001), eq(adminId), eq(2), eq(Map.of("gpu_devices", "0")));
    }

    @Test
    void nodeSettingsEndpoints_requireTheirFieldsAndLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/node_settings/get").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id is required"));
        mvc.perform(post("/logosdb/node_settings/replace").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"expected_revision\":1,\"settings\":{}}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id is required"));
        mvc.perform(post("/logosdb/node_settings/replace").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"settings\":{}}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("expected_revision is required"));
        mvc.perform(post("/logosdb/node_settings/replace").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"expected_revision\":1}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("settings is required"));

        for (String path : new String[] {"/logosdb/node_settings/get", "/logosdb/node_settings/replace"}) {
            mvc.perform(post(path).with(TestJwt.adminUser()).contentType("application/json")
                    .content("{\"provider_id\":6001,\"expected_revision\":1,\"settings\":{}}"))
               .andExpect(status().isForbidden());
            mvc.perform(post(path).contentType("application/json").content("{}"))
               .andExpect(status().isUnauthorized());
        }
        verify(workerAdminClient, never()).getNodeSettings(anyInt());
        verify(workerAdminClient, never()).replaceNodeSettings(anyInt(), any(), anyInt(), any());
    }

    @Test
    void nodeSettingsEndpoints_passTheOrchestratorsRefusalThroughOrAnswer503() throws Exception {
        when(workerAdminClient.replaceNodeSettings(anyInt(), any(), anyInt(), any())).thenThrow(
            HttpClientErrorException.create(HttpStatus.CONFLICT, "Conflict", HttpHeaders.EMPTY,
                "{\"error\":\"Settings changed meanwhile (revision 5); reload them\"}"
                    .getBytes(StandardCharsets.UTF_8), StandardCharsets.UTF_8));
        when(workerAdminClient.getNodeSettings(6001)).thenThrow(new RuntimeException("connection refused"));

        mvc.perform(post("/logosdb/node_settings/replace").with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"expected_revision\":1,\"settings\":{}}"))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.error").value("Settings changed meanwhile (revision 5); reload them"));
        mvc.perform(post("/logosdb/node_settings/get").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001}"))
           .andExpect(status().isServiceUnavailable());
    }

    @Test
    void nodeConfigEndpoints_requireTheirFields() throws Exception {
        for (String path : new String[] {"/logosdb/node_config/get", "/logosdb/node_config/insights"}) {
            mvc.perform(post(path).with(TestJwt.logosAdmin()).contentType("application/json").content("{}"))
               .andExpect(status().isBadRequest())
               .andExpect(jsonPath("$.error").value("provider_id is required"));
        }
        mvc.perform(post("/logosdb/node_config/replace").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"expected_revision\":1,\"entries\":[]}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id is required"));
        mvc.perform(post("/logosdb/node_config/replace").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"entries\":[]}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("expected_revision is required"));
        mvc.perform(post("/logosdb/node_config/replace").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001,\"expected_revision\":1}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("entries is required"));
        verify(workerAdminClient, never()).replaceNodeConfig(anyInt(), any(), anyInt(), any());
    }

    @Test
    void nodeConfigEndpoints_requireLogosAdmin() throws Exception {
        for (String path : new String[] {"/logosdb/node_config/get", "/logosdb/node_config/insights",
                "/logosdb/node_config/replace"}) {
            mvc.perform(post(path).with(TestJwt.adminUser()).contentType("application/json")
                    .content("{\"provider_id\":6001,\"expected_revision\":1,\"entries\":[]}"))
               .andExpect(status().isForbidden());
            mvc.perform(post(path).contentType("application/json").content("{}"))
               .andExpect(status().isUnauthorized());
        }
        verify(workerAdminClient, never()).getNodeConfig(anyInt());
        verify(workerAdminClient, never()).nodeConfigInsights(anyInt());
        verify(workerAdminClient, never()).replaceNodeConfig(anyInt(), any(), anyInt(), any());
    }

    @Test
    void nodeConfigEndpoints_passTheOrchestratorsRefusalThrough() throws Exception {
        when(workerAdminClient.getNodeConfig(6001)).thenThrow(HttpClientErrorException.create(
            HttpStatus.NOT_FOUND, "Not Found", HttpHeaders.EMPTY,
            "{\"error\":\"Provider 6001 not found\"}".getBytes(StandardCharsets.UTF_8), StandardCharsets.UTF_8));
        when(workerAdminClient.replaceNodeConfig(anyInt(), any(), anyInt(), any())).thenThrow(
            HttpClientErrorException.create(HttpStatus.CONFLICT, "Conflict", HttpHeaders.EMPTY,
                "{\"error\":\"Configuration changed meanwhile (revision 5); reload it\"}"
                    .getBytes(StandardCharsets.UTF_8), StandardCharsets.UTF_8));

        mvc.perform(post("/logosdb/node_config/get").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"provider_id\":6001}"))
           .andExpect(status().isNotFound())
           .andExpect(jsonPath("$.error").value("Provider 6001 not found"));
        mvc.perform(post("/logosdb/node_config/replace").with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"expected_revision\":4,\"entries\":[]}"))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.error").value(containsString("revision 5")));
    }

    @Test
    void nodeConfigEndpoints_answer503WhenTheOrchestratorIsUnreachable() throws Exception {
        when(workerAdminClient.nodeConfigInsights(6001)).thenThrow(new IllegalStateException("not configured"));
        when(workerAdminClient.replaceNodeConfig(anyInt(), any(), anyInt(), any()))
            .thenThrow(new IllegalStateException("not configured"));
        when(workerAdminClient.getNodeConfig(6001)).thenThrow(new IllegalStateException("not configured"));

        for (String path : new String[] {"/logosdb/node_config/get", "/logosdb/node_config/insights"}) {
            mvc.perform(post(path).with(TestJwt.logosAdmin()).contentType("application/json")
                    .content("{\"provider_id\":6001}"))
               .andExpect(status().isServiceUnavailable())
               .andExpect(jsonPath("$.error").value("not configured"));
        }
        mvc.perform(post("/logosdb/node_config/replace").with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"expected_revision\":4,\"entries\":[]}"))
           .andExpect(status().isServiceUnavailable());
    }

    // ------------------------------------------------------------ maintenance slot

    @Test
    void maintenanceEndpoints_requireLogosAdmin() throws Exception {
        mvc.perform(get("/logosdb/maintenance")
                .with(TestJwt.adminUser()))
           .andExpect(status().isForbidden());
        mvc.perform(post("/logosdb/maintenance/release_calibration")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"claim_token\":\"t\"}"))
           .andExpect(status().isForbidden());
        verify(workerAdminClient, never()).maintenanceStatus();
        verify(workerAdminClient, never()).releaseCalibrationClaim(anyInt(), anyString());
    }

    @Test
    void nodeReleaseRequiresLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/maintenance/release_node")
                .with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"provider_id\":6001,\"deployment_id\":\"deploy-1\"}"))
            .andExpect(status().isForbidden());
        mvc.perform(post("/logosdb/maintenance/release_node")
                .with(TestJwt.testUser()).contentType("application/json")
                .content("{\"provider_id\":6001,\"deployment_id\":\"deploy-1\"}"))
            .andExpect(status().isForbidden());
        verify(workerAdminClient, never()).releaseNodeMaintenance(anyInt(), anyString());
    }

    @Test
    void nodeReleaseRecordsTheSelectedDeployment() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE action = 'provider.node_maintenance_released'");
        when(workerAdminClient.releaseNodeMaintenance(6001, "deploy-1"))
            .thenReturn(ResponseEntity.ok(Map.of("released", true)));
        mvc.perform(post("/logosdb/maintenance/release_node")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"provider_id\":6001,\"deployment_id\":\"deploy-1\"}"))
            .andExpect(status().isOk());
        verify(workerAdminClient).releaseNodeMaintenance(6001, "deploy-1");
        assertEquals(1, jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'provider.node_maintenance_released' "
                + "AND target_id = '6001'", Integer.class));
    }

    @Test
    void maintenanceStatus_proxiesTheOrchestratorView() throws Exception {
        when(workerAdminClient.maintenanceStatus())
            .thenReturn(ResponseEntity.ok(Map.of("free", false, "limit", 1)));

        mvc.perform(get("/logosdb/maintenance")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.free").value(false))
           .andExpect(jsonPath("$.limit").value(1));
    }

    @Test
    void maintenanceStatus_reportsAnUnreachableOrchestrator() throws Exception {
        when(workerAdminClient.maintenanceStatus())
            .thenThrow(new IllegalStateException("Orchestrator URL or internal secret not configured"));

        mvc.perform(get("/logosdb/maintenance")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isServiceUnavailable())
           .andExpect(jsonPath("$.error").value("Orchestrator URL or internal secret not configured"));
    }

    @Test
    void releaseCalibrationClaim_requiresProviderAndToken() throws Exception {
        mvc.perform(post("/logosdb/maintenance/release_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and claim_token are required"));
        verify(workerAdminClient, never()).releaseCalibrationClaim(anyInt(), anyString());
    }

    @Test
    void releaseCalibrationClaim_forwardsAndRecordsTheRelease() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE action = 'provider.calibration_claim_released'");
        when(workerAdminClient.releaseCalibrationClaim(6001, "claim-1"))
            .thenReturn(ResponseEntity.ok(Map.of("released", true, "forced", true)));

        mvc.perform(post("/logosdb/maintenance/release_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"claim_token\":\"claim-1\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.forced").value(true));

        verify(workerAdminClient).releaseCalibrationClaim(6001, "claim-1");
        Map<String, Object> entry = jdbc.queryForMap(
            "SELECT target_type, target_id, CAST(before_state AS text) AS before_state, "
                + "CAST(after_state AS text) AS after_state FROM audit_log "
                + "WHERE action = 'provider.calibration_claim_released'");
        assertEquals("provider", entry.get("target_type"));
        assertEquals("6001", entry.get("target_id"));
        assertTrue(entry.get("before_state").toString().contains("claim-1"));
        assertTrue(entry.get("after_state").toString().contains("\"confirmed_by_worker\": false"));
    }

    @Test
    void releaseCalibrationClaim_passesARefusalThroughWithoutAuditEntry() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE action = 'provider.calibration_claim_released'");
        when(workerAdminClient.releaseCalibrationClaim(6001, "claim-1"))
            .thenThrow(HttpClientErrorException.create(HttpStatus.CONFLICT, "Conflict", HttpHeaders.EMPTY,
                "{\"detail\":\"The worker still reports a calibration session\"}".getBytes(StandardCharsets.UTF_8),
                StandardCharsets.UTF_8));

        mvc.perform(post("/logosdb/maintenance/release_calibration")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"claim_token\":\"claim-1\"}"))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.detail").value("The worker still reports a calibration session"));

        assertEquals(0, jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'provider.calibration_claim_released'", Integer.class));
    }

    @Test
    void releaseRecovery_requiresLogosAdmin() throws Exception {
        mvc.perform(post("/logosdb/maintenance/release_recovery")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"model_provider_id\":31}"))
           .andExpect(status().isForbidden());
        mvc.perform(post("/logosdb/maintenance/release_recovery")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"model_provider_id\":31,\"force\":true}"))
           .andExpect(status().isForbidden());
        verify(workerAdminClient, never()).releaseRecovery(anyInt(), anyBoolean());
    }

    @Test
    void releaseRecovery_requiresTheDeployment() throws Exception {
        mvc.perform(post("/logosdb/maintenance/release_recovery")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"force\":true}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("model_provider_id is required"));
        verify(workerAdminClient, never()).releaseRecovery(anyInt(), anyBoolean());
    }

    @Test
    void releaseRecovery_forwardsAndRecordsTheRelease() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE action = 'provider.nightly_recovery_released'");
        when(workerAdminClient.releaseRecovery(31, false))
            .thenReturn(ResponseEntity.ok(Map.of("released", true, "forced", false)));

        mvc.perform(post("/logosdb/maintenance/release_recovery")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_provider_id\":31}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.forced").value(false));

        verify(workerAdminClient).releaseRecovery(31, false);
        Map<String, Object> entry = jdbc.queryForMap(
            "SELECT target_type, target_id, CAST(after_state AS text) AS after_state FROM audit_log "
                + "WHERE action = 'provider.nightly_recovery_released'");
        assertEquals("model_provider", entry.get("target_type"));
        assertEquals("31", entry.get("target_id"));
        assertTrue(entry.get("after_state").toString().contains("\"forced\": false"));
    }

    @Test
    void releaseRecovery_forwardsForce() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE action = 'provider.nightly_recovery_released'");
        when(workerAdminClient.releaseRecovery(31, true))
            .thenReturn(ResponseEntity.ok(Map.of("released", true, "forced", true)));

        mvc.perform(post("/logosdb/maintenance/release_recovery")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_provider_id\":31,\"force\":true}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.forced").value(true));

        verify(workerAdminClient).releaseRecovery(31, true);
        String after = jdbc.queryForObject(
            "SELECT CAST(after_state AS text) FROM audit_log WHERE action = 'provider.nightly_recovery_released'",
            String.class);
        assertTrue(after.contains("\"forced\": true"));
    }

    @Test
    void releaseRecovery_passesARefusalThroughWithoutAuditEntry() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE action = 'provider.nightly_recovery_released'");
        when(workerAdminClient.releaseRecovery(31, false))
            .thenThrow(HttpClientErrorException.create(HttpStatus.CONFLICT, "Conflict", HttpHeaders.EMPTY,
                "{\"detail\":\"The lane does not run its original settings yet\"}".getBytes(StandardCharsets.UTF_8),
                StandardCharsets.UTF_8));

        mvc.perform(post("/logosdb/maintenance/release_recovery")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_provider_id\":31}"))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.detail").value("The lane does not run its original settings yet"));

        assertEquals(0, jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'provider.nightly_recovery_released'", Integer.class));
    }

    // ------------------------------------------------------------ lane locks

    @Test
    void laneLocks_requireLogosAdmin() throws Exception {
        mvc.perform(get("/logosdb/providers/logosnode/lanes/locks")
                .with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
        mvc.perform(post("/logosdb/providers/logosnode/lanes/lock")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isForbidden());
        mvc.perform(post("/logosdb/providers/logosnode/lanes/unlock")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isForbidden());
        assertEquals(0, lockCount());
    }

    @Test
    void lockLane_requiresProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/lock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));
        mvc.perform(post("/logosdb/providers/logosnode/lanes/unlock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isBadRequest());
    }

    @Test
    void lockLane_storesTheLockAndListsIt() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE target_type = 'lane'");
        mvc.perform(post("/logosdb/providers/logosnode/lanes/lock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\",\"model_name\":\"embed-model\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.provider_id").value(6001))
           .andExpect(jsonPath("$.lane_id").value("lane-1"))
           .andExpect(jsonPath("$.model_name").value("embed-model"))
           .andExpect(jsonPath("$.locked_at").exists());

        mvc.perform(get("/logosdb/providers/logosnode/lanes/locks")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1))
           .andExpect(jsonPath("$[0].lane_id").value("lane-1"))
           .andExpect(jsonPath("$[0].model_name").value("embed-model"));

        Integer audited = jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'lane.locked' AND target_id = '6001/lane-1'",
            Integer.class);
        assertEquals(1, audited);
    }

    @Test
    void lockAndUnlock_pushTheChangeToTheOrchestrator() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/lock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isOk());
        verify(orchestratorNotificationService).notifyLaneLock(eq(6001), eq("lane-1"), eq(true), anyLong(), isNull());

        mvc.perform(post("/logosdb/providers/logosnode/lanes/unlock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isOk());
        verify(orchestratorNotificationService).notifyLaneLock(eq(6001), eq("lane-1"), eq(false), anyLong());

        // Unlocking a lane that is not locked changes nothing and pushes nothing.
        mvc.perform(post("/logosdb/providers/logosnode/lanes/unlock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isOk());
        verify(orchestratorNotificationService, times(1)).notifyLaneLock(eq(6001), eq("lane-1"), eq(false), anyLong());
    }

    @Test
    void everyLockChange_carriesAHigherRevisionForTheLane() {
        jdbc.update("DELETE FROM audit_log WHERE target_type = 'lane'");
        laneLockService.lock(null, 6001, "lane-1", "embed-model");
        long locked = revision();
        laneLockService.unlock(6001, "lane-1");
        long unlocked = revision();
        laneLockService.lock(null, 6001, "lane-1", null);
        long relocked = revision();

        assertTrue(locked < unlocked && unlocked < relocked);
        org.mockito.InOrder order = org.mockito.Mockito.inOrder(orchestratorNotificationService);
        order.verify(orchestratorNotificationService).notifyLaneLock(6001, "lane-1", true, locked, null);
        order.verify(orchestratorNotificationService).notifyLaneLock(6001, "lane-1", false, unlocked);
        order.verify(orchestratorNotificationService).notifyLaneLock(6001, "lane-1", true, relocked, null);
        // A relock after an unlock is a new lock, not a refresh of the old one.
        assertEquals(1, lockCount());
        assertEquals(2, auditCount("lane.locked"));
    }

    @Test
    void lockLane_isIdempotent() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE target_type = 'lane'");
        for (int i = 0; i < 2; i++) {
            mvc.perform(post("/logosdb/providers/logosnode/lanes/lock")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\",\"model_name\":\"embed-model\"}"))
               .andExpect(status().isOk());
        }
        assertEquals(1, lockCount());
        // The second lock changed nothing, so the trail holds one entry.
        Integer audited = jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'lane.locked' AND target_id = '6001/lane-1'",
            Integer.class);
        assertEquals(1, audited);
    }

    @Test
    void workerLock_isAuditedAsAWorkerChange() {
        jdbc.update("DELETE FROM audit_log WHERE target_type IN ('lane', 'worker')");
        laneLockService.lock(null, 6001, LaneLockService.WORKER_LANE_ID, null);
        laneLockService.unlock(6001, LaneLockService.WORKER_LANE_ID);

        assertEquals(1, jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'worker.locked' AND target_id = '6001'", Integer.class));
        assertEquals(1, jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'worker.unlocked' AND target_id = '6001'", Integer.class));
        assertEquals(0, auditCount("lane.locked"));
    }

    @Test
    void newLock_startsWithoutTheRestoreRecordOfAnEarlierOne() {
        laneLockService.lock(null, 6001, "lane-1", "embed-model");
        jdbc.update("UPDATE lane_locks SET restore_lanes = '{\"lane-1\": {\"sleeping\": false}}' "
            + "WHERE provider_id = 6001 AND lane_id = 'lane-1'");

        // Locking a locked lane again keeps what the planner recorded, and
        // the push carries it, so the planner never holds an older record.
        laneLockService.lock(null, 6001, "lane-1", "embed-model");
        assertEquals(1, restoreRecords());
        verify(orchestratorNotificationService).notifyLaneLock(eq(6001), eq("lane-1"), eq(true), anyLong(), notNull());

        laneLockService.unlock(6001, "lane-1");
        laneLockService.lock(null, 6001, "lane-1", "embed-model");
        assertEquals(0, restoreRecords());
    }

    @Test
    void confirmingUnloadCannotClearANewerLockOrTheWorkerLock() {
        laneLockService.lock(null, 6001, "lane-1", "embed-model");
        long oldRevision = laneLockService.lockedRevision(6001, "lane-1");
        laneLockService.unlock(6001, "lane-1");
        laneLockService.lock(null, 6001, "lane-1", "embed-model");
        laneLockService.lock(null, 6001, LaneLockService.WORKER_LANE_ID, null);

        assertFalse(laneLockService.unlockIfUnchanged(6001, "lane-1", oldRevision));
        assertTrue(laneLockService.unlockIfUnchanged(6001, "lane-1",
            laneLockService.lockedRevision(6001, "lane-1")));
        assertNull(laneLockService.lockedRevision(6001, "lane-1"));
        assertNotNull(laneLockService.lockedRevision(6001, LaneLockService.WORKER_LANE_ID));
    }

    private int restoreRecords() {
        return jdbc.queryForObject(
            "SELECT COUNT(*) FROM lane_locks WHERE restore_lanes IS NOT NULL", Integer.class);
    }

    @Test
    void concurrentFirstLocksAndUnlocks_recordOneTransitionEach() throws Exception {
        jdbc.update("DELETE FROM audit_log WHERE target_type = 'lane'");
        runTogether(() -> laneLockService.lock(null, 6001, "lane-1", "embed-model"));
        assertEquals(1, lockCount());
        assertEquals(1, auditCount("lane.locked"));

        runTogether(() -> laneLockService.unlock(6001, "lane-1"));
        assertEquals(0, lockCount());
        assertEquals(1, auditCount("lane.unlocked"));
    }

    /** Runs the action on several threads released at the same instant. */
    private void runTogether(Runnable action) throws Exception {
        int threads = 4;
        CountDownLatch start = new CountDownLatch(1);
        java.util.concurrent.ExecutorService pool = java.util.concurrent.Executors.newFixedThreadPool(threads);
        try {
            java.util.List<java.util.concurrent.Future<?>> futures = new java.util.ArrayList<>();
            for (int i = 0; i < threads; i++) {
                futures.add(pool.submit(() -> {
                    start.await();
                    action.run();
                    return null;
                }));
            }
            start.countDown();
            for (java.util.concurrent.Future<?> f : futures) {
                f.get(30, TimeUnit.SECONDS);
            }
        } finally {
            pool.shutdownNow();
        }
    }

    private int auditCount(String action) {
        Integer n = jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = ? AND target_id = '6001/lane-1'", Integer.class, action);
        return n == null ? 0 : n;
    }

    @Test
    void lockLane_unknownProviderIsNotFound() throws Exception {
        mvc.perform(post("/logosdb/providers/logosnode/lanes/lock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":999999,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isNotFound());
        assertEquals(0, lockCount());
    }

    @Test
    void unlockLane_removesTheLockAndIsIdempotent() throws Exception {
        jdbc.update("INSERT INTO lane_locks (provider_id, lane_id, model_name) VALUES (6001, 'lane-1', 'm')");

        mvc.perform(post("/logosdb/providers/logosnode/lanes/unlock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.unlocked").value(true));
        assertEquals(0, lockCount());

        mvc.perform(post("/logosdb/providers/logosnode/lanes/unlock")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_id\":6001,\"lane_id\":\"lane-1\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.unlocked").value(false));
    }

    @Test
    void laneLock_isRemovedWithItsProvider() throws Exception {
        jdbc.update("INSERT INTO lane_locks (provider_id, lane_id) VALUES (6001, 'lane-1')");
        jdbc.update("DELETE FROM model_provider WHERE provider_id = 6001");
        jdbc.update("DELETE FROM providers WHERE id = 6001");
        assertEquals(0, lockCount());
    }

    private long revision() {
        Long n = jdbc.queryForObject(
            "SELECT revision FROM lane_locks WHERE provider_id = 6001 AND lane_id = 'lane-1'", Long.class);
        return n == null ? -1 : n;
    }

    private int lockCount() {
        Integer n = jdbc.queryForObject("SELECT COUNT(*) FROM lane_locks WHERE locked", Integer.class);
        return n == null ? 0 : n;
    }
}
