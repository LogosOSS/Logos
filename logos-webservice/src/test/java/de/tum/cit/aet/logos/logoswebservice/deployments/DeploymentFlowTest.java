package de.tum.cit.aet.logos.logoswebservice.deployments;

import static org.assertj.core.api.Assertions.assertThat;
import static org.hamcrest.Matchers.hasSize;
import static org.hamcrest.Matchers.nullValue;
import static org.mockito.Mockito.when;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.delete;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.ResultActions;
import org.springframework.test.web.servlet.request.RequestPostProcessor;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.ExportImport;
import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeploymentReportService;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeployerService;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.GitHubBuildSource;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeployerRepository;
import java.util.UUID;
import java.util.concurrent.atomic.AtomicReference;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * The whole way through the webservice: an admin makes the core deployer, the worker asks for orders with the key of its
 * provider, the admin starts a plan, the deployers ask for orders and report, and the plan moves on. The database is a
 * real PostgreSQL, so the changelog and the mapping of the entities are checked as well. This Logos is not protected
 * (like Dev and Test), so app admins and app developers deploy too; {@link DeploymentProtectionTest} covers the
 * protected one.
 */
@SpringBootTest
@AutoConfigureMockMvc
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.auth.roles.logos-admin=itg-admin",
    "logos.auth.roles.app-admin=chair-member",
    "logos.auth.sync-debounce-minutes=5",
    "logos.deployments.protect=false",
    "logos.deployments.environment=logos-dev.example.org",
})
@Sql(scripts = "/sql/seed-identity.sql", executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(statements = {
    "DELETE FROM agent_worker_registry",
    "DELETE FROM deployment_steps",
    "DELETE FROM deployment_plans",
    "DELETE FROM deployers",
    "DELETE FROM providers WHERE id BETWEEN 9201 AND 9209",
    "DELETE FROM notifications WHERE type IN ('deployment', 'deployment_failed')",
}, executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
@Sql(scripts = "/sql/cleanup-identity.sql", executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class DeploymentFlowTest {

    /** The logosnode provider of the worker of most tests, and the worker key that its node manager presents. */
    private static final int WORKER_PROVIDER = 9201;
    private static final String WORKER_KEY = "worker-key-of-dev-worker";

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired ObjectMapper json;
    @Autowired DeploymentReportService reports;
    @Autowired DeployerService deployerService;
    @Autowired DeployerRepository deployerRepository;
    @Autowired TransactionTemplate transactions;
    @MockitoBean JwtDecoder jwtDecoder;
    /** GitHub and the registry. Without a stubbed run, a moving tag has no build and is deployed as it is. */
    @MockitoBean GitHubBuildSource github;

    // ------------------------------------------------------------------ helpers

    private JsonNode body(ResultActions result) throws Exception {
        return json.readTree(result.andReturn().getResponse().getContentAsString());
    }

    private JsonNode createDeployer(String name, String kind) throws Exception {
        return body(mvc.perform(post("/deployments/deployers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content(json.writeValueAsString(Map.of("name", name, "kind", kind))))
            .andExpect(status().isCreated()));
    }

    private ResultActions rawPoll(String key) throws Exception {
        return mvc.perform(post("/deployments/deployer/poll")
            .header("Authorization", "Bearer " + key)
            .contentType("application/json")
            .content("{\"wait_s\":0,\"kind\":\"core\",\"version\":\"0.1.0\"}"));
    }

    private JsonNode poll(String key) throws Exception {
        return body(rawPoll(key).andExpect(status().isOk()));
    }

    private Map<String, Object> snapshot(String id, String phase, String outcome, String message) {
        Map<String, Object> item = new LinkedHashMap<>();
        item.put("id", id);
        item.put("phase", phase);
        item.put("outcome", outcome);
        item.put("message", message);
        item.put("requested_by", "Test User");
        item.put("started_at", "2026-11-07T10:00:00Z");
        item.put("finished_at", outcome == null ? null : "2026-11-07T10:03:00Z");
        item.put("events", List.of(Map.of("at", "2026-11-07T10:00:01Z", "phase", phase, "note", "a note")));
        return item;
    }

    private JsonNode report(String key, Map<String, Object>... items) throws Exception {
        return body(mvc.perform(post("/deployments/deployer/report")
                .header("Authorization", "Bearer " + key)
                .contentType("application/json")
                .content(json.writeValueAsString(Map.of("kind", "core", "version", "0.1.0", "deployments", List.of(items)))))
            .andExpect(status().isOk()));
    }

    private ResultActions rawStart(String tag) throws Exception {
        return startAs(TestJwt.logosAdmin(), tag);
    }

    private ResultActions startAs(RequestPostProcessor user, String tag) throws Exception {
        return mvc.perform(post("/deployments/plans")
            .with(user)
            .contentType("application/json")
            .content(json.writeValueAsString(Map.of("tag", tag))));
    }

    /** The items about ended steps in the bell of this user. */
    private void expectFailedStepItems(RequestPostProcessor user, int count) throws Exception {
        mvc.perform(get("/me/notifications").with(user))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.content[?(@.type == 'deployment_failed')]", hasSize(count)));
    }

    private JsonNode plan(String id) throws Exception {
        return body(mvc.perform(get("/deployments/plans/" + id).with(TestJwt.logosAdmin())).andExpect(status().isOk()));
    }

    private JsonNode step(JsonNode plan, String deployerName) {
        for (JsonNode step : plan.get("step_details")) {
            if (deployerName.equals(step.get("deployer_name").asText())) {
                return step;
            }
        }
        throw new AssertionError("no step for " + deployerName + " in " + plan);
    }

    /** A provider the way a worker registers: its key is the worker key that the node manager presents as LOGOS_API_KEY. */
    private void provider(int id, String name, String type, String key) {
        jdbc.update("INSERT INTO providers (id, name, base_url, provider_type, auth_name, auth_format, api_key) "
            + "VALUES (?, ?, '', CAST(? AS provider_type_enum), '', '{}', ?)", id, name, type, key);
    }

    /** An online core deployer and one worker. Returns {coreKey, workerKey}. */
    private String[] coreAndWorker() throws Exception {
        String coreKey = createDeployer("dev-core", "core").get("key").asText();
        provider(WORKER_PROVIDER, "dev-worker", "logosnode", WORKER_KEY);
        poll(coreKey);
        poll(WORKER_KEY);
        return new String[] {coreKey, WORKER_KEY};
    }

    // ------------------------------------------------------------------ deployers

    @Test
    void aDeployerKeyIsShownOnceAndOnlyItsHashIsStored() throws Exception {
        JsonNode created = createDeployer("dev-core", "core");
        String key = created.get("key").asText();

        assertThat(key).hasSize(64);
        String stored = jdbc.queryForObject("SELECT key_hash FROM deployers", String.class);
        assertThat(stored).hasSize(64).isNotEqualTo(key);

        String listing = mvc.perform(get("/deployments/deployers").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andReturn().getResponse().getContentAsString();
        assertThat(listing).contains("dev-core").doesNotContain(key).doesNotContain(stored);
    }

    @Test
    void appAdminsAndAppDevelopersUseThePageButNotTheDeployers() throws Exception {
        String coreKey = createDeployer("dev-core", "core").get("key").asText();
        String coreId = jdbc.queryForObject("SELECT id::text FROM deployers WHERE name = 'dev-core'", String.class);

        for (RequestPostProcessor user : List.of(TestJwt.testUser(), TestJwt.adminUser())) {
            mvc.perform(get("/deployments/overview").with(user)).andExpect(status().isOk());
            mvc.perform(get("/deployments/plans").with(user)).andExpect(status().isOk());
            mvc.perform(get("/deployments/builds").with(user)).andExpect(status().isOk());
            mvc.perform(get("/deployments/check").param("tag", "latest").with(user)).andExpect(status().isOk());
            mvc.perform(get("/me").with(user)).andExpect(jsonPath("$.can_deploy").value(true));

            // The deployers and their keys stay with the Logos admins.
            mvc.perform(get("/deployments/deployers").with(user)).andExpect(status().isForbidden());
            mvc.perform(post("/deployments/deployers")
                    .with(user)
                    .contentType("application/json")
                    .content(json.writeValueAsString(Map.of("name", "other-core", "kind", "core"))))
                .andExpect(status().isForbidden());
            mvc.perform(post("/deployments/deployers/" + coreId + "/key").with(user)).andExpect(status().isForbidden());
            mvc.perform(delete("/deployments/deployers/" + coreId).with(user)).andExpect(status().isForbidden());
        }
        // The refused calls changed nothing: the deployer and its key are still there.
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployers", Integer.class)).isEqualTo(1);
        poll(coreKey);
    }

    @Test
    void aDeployerNeedsAKnownKeyAndAKnownKind() throws Exception {
        rawPoll("not-a-key").andExpect(status().isUnauthorized());
        mvc.perform(post("/deployments/deployer/poll")).andExpect(status().isUnauthorized());
        mvc.perform(post("/deployments/deployers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"x\",\"kind\":\"banana\"}"))
            .andExpect(status().isBadRequest());
    }

    @Test
    void oneAgentWorkerUsesItsOwnRotatableKeyAndNoProvider() throws Exception {
        JsonNode created = createDeployer("agent-host", "agent_worker");
        JsonNode deployer = created.get("deployer");
        String oldKey = created.get("key").asText();
        assertThat(deployer.get("kind").asText()).isEqualTo("agent_worker");
        assertThat(deployer.has("key")).isFalse();
        assertThat(jdbc.queryForObject("SELECT provider_id FROM deployers WHERE id = ?::uuid",
            Integer.class, deployer.get("id").asText())).isNull();
        poll(oldKey);
        mvc.perform(post("/deployments/deployers").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"name\":\"second-agent\",\"kind\":\"agent_worker\"}"))
            .andExpect(status().isConflict());

        String path = "/deployments/deployers/" + deployer.get("id").asText();
        String newKey = body(mvc.perform(post(path + "/key").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())).get("key").asText();
        rawPoll(oldKey).andExpect(status().isUnauthorized());
        poll(newKey);
        mvc.perform(delete(path).with(TestJwt.logosAdmin())).andExpect(status().isNoContent());
        rawPoll(newKey).andExpect(status().isUnauthorized());
    }

    @Test
    void agentExecutionHostRequiresAnOnlineDeployerBeforeTheCoreChanges() throws Exception {
        String core = createDeployer("core-host", "core").get("key").asText();
        poll(core);
        jdbc.update("""
            INSERT INTO agent_worker_registry(environment, worker_id, installation_id, last_contact, ready, resources)
            VALUES ('dev', 'agent-host', gen_random_uuid(), now(), true, '{}')
            """);
        mvc.perform(get("/deployments/overview").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.can_start").value(false));
        rawStart("1.0.2").andExpect(status().isConflict())
            .andExpect(jsonPath("$.detail").value("The dedicated agent worker requires an agent-worker deployer. Add it on the Deployments page."));

        String agent = createDeployer("agent-host", "agent_worker").get("key").asText();
        rawStart("1.0.2").andExpect(status().isConflict())
            .andExpect(jsonPath("$.detail").value("The agent-worker deployer agent-host has not connected yet."));
        poll(agent);
        jdbc.update("UPDATE deployers SET last_seen_at = now() - interval '1 hour' WHERE kind = 'agent_worker'");
        rawStart("1.0.2").andExpect(status().isConflict());
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_plans", Integer.class)).isZero();
    }

    @ParameterizedTest
    @ValueSource(strings = {"succeeded", "failed"})
    void theAgentWorkerReportsItsOwnStepAfterTheCoreAndThePlanRecordsItsResult(String result) throws Exception {
        String core = createDeployer("core-host", "core").get("key").asText();
        String agent = createDeployer("agent-host", "agent_worker").get("key").asText();
        poll(core);
        poll(agent);
        JsonNode started = body(rawStart("1.0.2").andExpect(status().isCreated()));
        String planId = started.get("id").asText();
        String coreStep = step(started, "core-host").get("id").asText();
        JsonNode agentStep = step(started, "agent-host");
        String agentId = agentStep.get("id").asText();
        assertThat(agentStep.get("kind").asText()).isEqualTo("agent_worker");
        assertThat(agentStep.get("status").asText()).isEqualTo("waiting");
        assertThat(poll(agent).get("orders")).isEmpty();
        report(agent, snapshot(coreStep, "done", "succeeded", "wrong host"));
        assertThat(step(plan(planId), "core-host").get("status").asText()).isEqualTo("ordered");
        report(core, snapshot(coreStep, "done", "succeeded", "core ready"));

        JsonNode order = poll(agent).get("orders").get(0);
        assertThat(order.get("id").asText()).isEqualTo(agentId);
        assertThat(order.get("tag").asText()).isEqualTo("1.0.2");
        assertThat(poll(agent).get("orders").get(0)).isEqualTo(order);
        report(agent, snapshot(agentId, "pulling", null, "pulling the selected build"));
        assertThat(poll(agent).get("orders")).isEmpty();
        Map<String, Object> terminal = snapshot(agentId, "done", result, "worker readiness result");
        report(agent, terminal);
        report(agent, terminal);
        JsonNode ended = plan(planId);
        assertThat(ended.get("status").asText()).isEqualTo(result);
        assertThat(step(ended, "agent-host").get("message").asText()).isEqualTo("worker readiness result");
    }

    @Test
    void aNameIsUsedOnce() throws Exception {
        createDeployer("dev-core", "core");

        mvc.perform(post("/deployments/deployers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"DEV-CORE\",\"kind\":\"core\"}"))
            .andExpect(status().isConflict());
    }

    @Test
    void aNewKeyReplacesTheOldOneAndARemovedDeployerLosesItsKey() throws Exception {
        JsonNode created = createDeployer("dev-core", "core");
        String oldKey = created.get("key").asText();
        String id = created.get("deployer").get("id").asText();
        poll(oldKey);

        String newKey = body(mvc.perform(post("/deployments/deployers/" + id + "/key").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())).get("key").asText();

        rawPoll(oldKey).andExpect(status().isUnauthorized());
        poll(newKey);
        mvc.perform(delete("/deployments/deployers/" + id).with(TestJwt.logosAdmin())).andExpect(status().isNoContent());
        rawPoll(newKey).andExpect(status().isUnauthorized());
    }

    @Test
    void aHeartbeatThatStartedBeforeANewKeyDoesNotBringTheOldKeyBack() throws Exception {
        JsonNode created = createDeployer("dev-core", "core");
        String oldKey = created.get("key").asText();
        UUID id = UUID.fromString(created.get("deployer").get("id").asText());
        AtomicReference<String> newKey = new AtomicReference<>();

        transactions.executeWithoutResult(status -> {
            deployerRepository.findById(id).orElseThrow(); // the heartbeat has read the row with the old key
            Thread other = new Thread(() -> newKey.set(deployerService.replaceKey(id).key()));
            other.start();
            try {
                other.join();
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
            deployerService.touch(id, "0.2.0");
        });

        rawPoll(oldKey).andExpect(status().isUnauthorized());
        poll(newKey.get());
    }

    // ------------------------------------------------------------------ workers

    @Test
    void aWorkerNeedsNoKeyOfItsOwnAndItsRowIsMadeAtTheFirstContact() throws Exception {
        provider(WORKER_PROVIDER, "dev-worker", "logosnode", WORKER_KEY);
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployers", Integer.class)).isZero();

        poll(WORKER_KEY);
        poll(WORKER_KEY);

        Map<String, Object> row = jdbc.queryForMap("SELECT name, kind, key_hash, provider_id FROM deployers");
        assertThat(row.get("name")).isEqualTo("dev-worker");
        assertThat(row.get("kind")).isEqualTo("worker");
        assertThat(row.get("key_hash")).isNull();
        assertThat(row.get("provider_id")).isEqualTo(WORKER_PROVIDER);
        mvc.perform(get("/deployments/deployers").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$[0].name").value("dev-worker"))
            .andExpect(jsonPath("$[0].kind").value("worker"))
            .andExpect(jsonPath("$[0].online").value(true));
        // Two first contacts at the same moment make one row: the second insert is a no-op.
        Integer again = transactions.execute(status ->
            deployerRepository.insertWorkerIfAbsent(UUID.randomUUID(), "other", WORKER_PROVIDER));
        assertThat(again).isZero();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployers", Integer.class)).isEqualTo(1);
    }

    @Test
    void aKeyThatIsNotAWorkerKeyIsRefused() throws Exception {
        provider(9202, "azure", "cloud", "key-of-another-service");
        provider(9203, "twin-a", "logosnode", "key-of-two-providers");
        provider(9204, "twin-b", "logosnode", "key-of-two-providers");

        // The key of a cloud provider belongs to another service. A key of two providers names no worker.
        rawPoll("key-of-another-service").andExpect(status().isUnauthorized());
        rawPoll("key-of-two-providers").andExpect(status().isUnauthorized());
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployers", Integer.class)).isZero();
    }

    @Test
    void aWorkerIsNotMadeOnThePageAndHasNoKeyToReplace() throws Exception {
        JsonNode refused = body(mvc.perform(post("/deployments/deployers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"deioma\",\"kind\":\"worker\"}"))
            .andExpect(status().isBadRequest()));
        assertThat(refused.get("error").asText()).contains("worker key");
        // A request without a kind makes a core deployer.
        mvc.perform(post("/deployments/deployers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"dev-core\"}"))
            .andExpect(status().isCreated())
            .andExpect(jsonPath("$.deployer.kind").value("core"));

        provider(WORKER_PROVIDER, "dev-worker", "logosnode", WORKER_KEY);
        poll(WORKER_KEY);
        String workerId = jdbc.queryForObject("SELECT id::text FROM deployers WHERE kind = 'worker'", String.class);
        mvc.perform(post("/deployments/deployers/" + workerId + "/key").with(TestJwt.logosAdmin()))
            .andExpect(status().isBadRequest());
        poll(WORKER_KEY);
    }

    @Test
    void aWorkerFollowsTheNameOfItsProvider() throws Exception {
        provider(WORKER_PROVIDER, "deioma", "logosnode", WORKER_KEY);
        poll(WORKER_KEY);

        jdbc.update("UPDATE providers SET name = 'deioma-gpu' WHERE id = ?", WORKER_PROVIDER);
        poll(WORKER_KEY);

        assertThat(jdbc.queryForObject("SELECT name FROM deployers", String.class)).isEqualTo("deioma-gpu");
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployers", Integer.class)).isEqualTo(1);
    }

    @Test
    void removingAProviderRemovesItsWorkerButNotTheHistory() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));

        jdbc.update("DELETE FROM providers WHERE id = ?", WORKER_PROVIDER);

        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployers WHERE kind = 'worker'", Integer.class)).isZero();
        rawPoll(keys[1]).andExpect(status().isUnauthorized());
        JsonNode kept = plan(plan.get("id").asText());
        assertThat(step(kept, "dev-worker").get("status").asText()).isEqualTo("waiting");
    }

    // ------------------------------------------------------------------ starting

    @Test
    void workersAloneDoNotMakeADeploymentPossible() throws Exception {
        provider(WORKER_PROVIDER, "dev-worker", "logosnode", WORKER_KEY);
        poll(WORKER_KEY);

        // The core goes first. A worker makes its own row, so it can be there before the core deployer is.
        mvc.perform(get("/deployments/overview").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$.can_start").value(false))
            .andExpect(jsonPath("$.blocked_reason").value("No core deployer is set up yet. The core deployer goes first."));
        rawStart("pr-93").andExpect(status().isConflict());
    }

    @Test
    void theOverviewSaysWhyADeploymentCannotStartYet() throws Exception {
        mvc.perform(get("/deployments/overview").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.requires_confirmation").value(false))
            .andExpect(jsonPath("$.deployers").isEmpty())
            .andExpect(jsonPath("$.can_start").value(false))
            .andExpect(jsonPath("$.blocked_reason").value("No deployer is set up yet."));
    }

    @Test
    void anOfflineCoreDeployerBlocksTheStart() throws Exception {
        createDeployer("dev-core", "core");

        rawStart("pr-93")
            .andExpect(status().isConflict())
            .andExpect(jsonPath("$.detail").value("The core deployer dev-core has not connected yet."));
    }

    @Test
    void aPlanIsTheCoreFirstAndThenTheWorkers() throws Exception {
        String[] keys = coreAndWorker();

        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));

        assertThat(plan.get("status").asText()).isEqualTo("running");
        assertThat(plan.get("initiator").asText()).isNotBlank();
        assertThat(step(plan, "dev-core").get("status").asText()).isEqualTo("ordered");
        assertThat(step(plan, "dev-worker").get("status").asText()).isEqualTo("waiting");

        // The worker has nothing to do yet. The core has one order: the id of the step, the tag and the kind.
        assertThat(poll(keys[1]).get("orders")).isEmpty();
        JsonNode orders = poll(keys[0]).get("orders");
        assertThat(orders).hasSize(1);
        assertThat(orders.get(0).get("id").asText()).isEqualTo(step(plan, "dev-core").get("id").asText());
        assertThat(orders.get(0).get("tag").asText()).isEqualTo("pr-93");
        assertThat(orders.get(0).get("kind").asText()).isEqualTo("core");
        // The order is handed out again until the deployer reports on it.
        assertThat(poll(keys[0]).get("orders")).hasSize(1);
    }

    @Test
    void aStartedDeploymentIsInTheAuditLogWithItsAdminAndTheHostThatStartedIt() throws Exception {
        coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));

        mvc.perform(get("/admin/audit-events").param("type", "deployment").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(1))
            .andExpect(jsonPath("$.events[0].deployment.id").value(plan.get("id").asText()))
            .andExpect(jsonPath("$.events[0].deployment.tag").value("pr-93"))
            .andExpect(jsonPath("$.events[0].deployment.status").value("running"))
            .andExpect(jsonPath("$.events[0].deployment.environment").value("logos-dev.example.org"))
            .andExpect(jsonPath("$.events[0].deployment.build.kind").value("moving"))
            .andExpect(jsonPath("$.events[0].source").value("local"))
            .andExpect(jsonPath("$.events[0].actor.user_id").value(1003))
            .andExpect(jsonPath("$.events[0].actor.name").value(plan.get("initiator").asText()));
    }

    @Test
    void theWorkersStartWhenTheCoreSucceededAndThePlanEndsWithTheLastStep() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String planId = plan.get("id").asText();
        String coreId = step(plan, "dev-core").get("id").asText();
        String workerId = step(plan, "dev-worker").get("id").asText();

        JsonNode acked = report(keys[0], snapshot(coreId, "pulling", null, ""));
        assertThat(acked.get("acked")).hasSize(1);
        assertThat(poll(keys[0]).get("orders")).isEmpty();
        assertThat(step(plan(planId), "dev-core").get("status").asText()).isEqualTo("running");
        assertThat(poll(keys[1]).get("orders")).isEmpty();

        report(keys[0], snapshot(coreId, "done", "succeeded", "now running tag pr-93"));

        JsonNode afterCore = plan(planId);
        assertThat(step(afterCore, "dev-core").get("status").asText()).isEqualTo("succeeded");
        assertThat(step(afterCore, "dev-worker").get("status").asText()).isEqualTo("ordered");
        assertThat(afterCore.get("status").asText()).isEqualTo("running");
        assertThat(poll(keys[1]).get("orders").get(0).get("id").asText()).isEqualTo(workerId);

        report(keys[1], snapshot(workerId, "done", "succeeded", "now running pr-93"));

        JsonNode ended = plan(planId);
        assertThat(ended.get("status").asText()).isEqualTo("succeeded");
        assertThat(ended.get("finished_at").isNull()).isFalse();
        assertThat(step(ended, "dev-core").get("events")).hasSize(1);
        assertThat(jdbc.queryForObject("SELECT count(*) FROM notifications WHERE type = 'deployment'", Integer.class))
            .isEqualTo(2);
    }

    @Test
    void aFailedCoreKeepsTheWorkersFromStartingAndSaysWhy() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String coreId = step(plan, "dev-core").get("id").asText();

        report(keys[0], snapshot(coreId, "done", "failed", "docker compose up failed: port is already allocated"));

        JsonNode ended = plan(plan.get("id").asText());
        assertThat(ended.get("status").asText()).isEqualTo("failed");
        assertThat(step(ended, "dev-worker").get("status").asText()).isEqualTo("cancelled");
        assertThat(ended.get("reason").asText()).isEqualTo("dev-core: docker compose up failed: port is already allocated");
        assertThat(poll(keys[1]).get("orders")).isEmpty();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM notifications WHERE type = 'deployment_failed'", Integer.class))
            .isEqualTo(1);
    }

    @Test
    void aDeploymentHasANumberThatGrows() throws Exception {
        coreAndWorker();
        JsonNode first = body(rawStart("pr-93").andExpect(status().isCreated()));
        mvc.perform(post("/deployments/plans/" + first.get("id").asText() + "/abandon").with(TestJwt.logosAdmin()));
        JsonNode second = body(rawStart("pr-94").andExpect(status().isCreated()));

        assertThat(second.get("number").asLong()).isEqualTo(first.get("number").asLong() + 1);
        assertThat(plan(first.get("id").asText()).get("number").asLong()).isEqualTo(first.get("number").asLong());
    }

    @Test
    void aSecondDeploymentIsRefusedWhileOneRuns() throws Exception {
        coreAndWorker();
        rawStart("pr-93").andExpect(status().isCreated());

        rawStart("pr-94")
            .andExpect(status().isConflict())
            .andExpect(jsonPath("$.detail").value("A deployment is running."));
        mvc.perform(get("/deployments/overview").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$.can_start").value(false))
            .andExpect(jsonPath("$.blocked_reason").value("A deployment is running."));
    }

    @Test
    void anAdminAbandonsAPlanAndCanStartAnother() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String planId = plan.get("id").asText();

        JsonNode abandoned = body(mvc.perform(post("/deployments/plans/" + planId + "/abandon").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()));

        assertThat(abandoned.get("status").asText()).isEqualTo("failed");
        assertThat(abandoned.get("abandoned_by").asText()).isNotBlank();
        assertThat(step(abandoned, "dev-core").get("status").asText()).isEqualTo("cancelled");
        assertThat(poll(keys[0]).get("orders")).isEmpty();
        mvc.perform(post("/deployments/plans/" + planId + "/abandon").with(TestJwt.logosAdmin()))
            .andExpect(status().isConflict());
        rawStart("pr-94").andExpect(status().isCreated());
    }

    @Test
    void anAppDeveloperDeploysUnderTheirOwnNameAndAbandonsOnlyTheirOwnDeployment() throws Exception {
        coreAndWorker();
        JsonNode plan = body(startAs(TestJwt.testUser(), "pr-93").andExpect(status().isCreated()));
        String path = "/deployments/plans/" + plan.get("id").asText();
        assertThat(plan.get("can_abandon").asBoolean()).isTrue();
        assertThat(jdbc.queryForObject("SELECT initiator_user_id FROM deployment_plans", Integer.class)).isEqualTo(1001);

        // Another person who is not a Logos admin sees the deployment but may not end it.
        mvc.perform(get(path).with(TestJwt.adminUser()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.can_abandon").value(false));
        mvc.perform(get("/deployments/plans").with(TestJwt.adminUser()))
            .andExpect(jsonPath("$[0].can_abandon").value(false));
        mvc.perform(post(path + "/abandon").with(TestJwt.adminUser())).andExpect(status().isForbidden());
        mvc.perform(get(path).with(TestJwt.logosAdmin())).andExpect(jsonPath("$.can_abandon").value(true));

        JsonNode abandoned = body(mvc.perform(post(path + "/abandon").with(TestJwt.testUser())).andExpect(status().isOk()));
        assertThat(abandoned.get("status").asText()).isEqualTo("failed");
        assertThat(abandoned.get("abandoned_by").asText()).isEqualTo(plan.get("initiator").asText());
        assertThat(abandoned.get("can_abandon").asBoolean()).isFalse();
        mvc.perform(post(path + "/abandon").with(TestJwt.testUser())).andExpect(status().isConflict());
        mvc.perform(post(path + "/abandon").with(TestJwt.adminUser())).andExpect(status().isForbidden());
    }

    @Test
    void aLogosAdminAbandonsTheDeploymentOfSomebodyElse() throws Exception {
        coreAndWorker();
        JsonNode plan = body(startAs(TestJwt.testUser(), "pr-93").andExpect(status().isCreated()));

        mvc.perform(post("/deployments/plans/" + plan.get("id").asText() + "/abandon").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.status").value("failed"));
    }

    @Test
    void afterAConfigurationImportOnlyALogosAdminAbandonsARunningDeployment() throws Exception {
        coreAndWorker();
        JsonNode plan = body(startAs(TestJwt.testUser(), "pr-93").andExpect(status().isCreated()));
        String path = "/deployments/plans/" + plan.get("id").asText();

        // In the export, the number of the starter belongs to another person: the two rows change all but their ids.
        Map<String, Object> data = ExportImport.export(mvc, json);
        @SuppressWarnings("unchecked")
        List<Map<String, Object>> users = (List<Map<String, Object>>) data.get("users");
        Map<String, Object> starter = users.stream().filter(user -> ((Number) user.get("id")).intValue() == 1001)
            .findFirst().orElseThrow();
        Map<String, Object> other = users.stream().filter(user -> ((Number) user.get("id")).intValue() == 1002)
            .findFirst().orElseThrow();
        for (String column : List.copyOf(starter.keySet())) {
            if (!column.equals("id")) {
                Object value = starter.get(column);
                starter.put(column, other.get(column));
                other.put(column, value);
            }
        }
        ExportImport.importData(mvc, json, data);

        mvc.perform(get("/me").with(TestJwt.adminUser())).andExpect(jsonPath("$.user_id").value(1001));
        mvc.perform(get(path).with(TestJwt.adminUser()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.status").value("running"))
            .andExpect(jsonPath("$.can_abandon").value(false));
        mvc.perform(post(path + "/abandon").with(TestJwt.adminUser())).andExpect(status().isForbidden());
        // The starter has another number now, so the plan no longer knows them. Their name stays in the history.
        mvc.perform(post(path + "/abandon").with(TestJwt.testUser())).andExpect(status().isForbidden());
        assertThat(jdbc.queryForMap("SELECT initiator, initiator_user_id FROM deployment_plans"))
            .containsEntry("initiator", plan.get("initiator").asText()).containsEntry("initiator_user_id", null);
        mvc.perform(post(path + "/abandon").with(TestJwt.logosAdmin())).andExpect(status().isOk());
    }

    @Test
    void theStarterLearnsHowEachStepEndedAndALogosAdminWhoStartedGetsOneItem() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode first = body(startAs(TestJwt.testUser(), "pr-93").andExpect(status().isCreated()));
        report(keys[0], snapshot(step(first, "dev-core").get("id").asText(), "done", "failed", "the health check failed"));

        expectFailedStepItems(TestJwt.testUser(), 1);
        expectFailedStepItems(TestJwt.logosAdmin(), 1);
        expectFailedStepItems(TestJwt.adminUser(), 0);

        // A Logos admin who starts a deployment is a starter and a Logos admin, and gets one item for each step.
        JsonNode second = body(rawStart("pr-94").andExpect(status().isCreated()));
        report(keys[0], snapshot(step(second, "dev-core").get("id").asText(), "done", "failed", "the health check failed"));

        expectFailedStepItems(TestJwt.logosAdmin(), 2);
        expectFailedStepItems(TestJwt.testUser(), 1);
    }

    @Test
    void theTagMustBeADockerTag() throws Exception {
        coreAndWorker();

        rawStart("a b").andExpect(status().isBadRequest());
        rawStart("previous").andExpect(status().isBadRequest());
    }

    // ------------------------------------------------------------------ early download

    /** A request for orders of a deployer that downloads early: it says which announcement it knows. */
    private JsonNode pollKnowing(String key, String knownPrefetch, int waitSeconds) throws Exception {
        return body(mvc.perform(post("/deployments/deployer/poll")
                .header("Authorization", "Bearer " + key)
                .contentType("application/json")
                .content(json.writeValueAsString(Map.of("wait_s", waitSeconds, "known_prefetch", knownPrefetch))))
            .andExpect(status().isOk()));
    }

    @Test
    void aWaitingWorkerIsToldWhatItCanDownloadWhileTheCoreIsDeployed() throws Exception {
        String[] keys = coreAndWorker();
        assertThat(pollKnowing(keys[1], "", 0).hasNonNull("prefetch")).isFalse();
        String planId = body(rawStart("pr-93").andExpect(status().isCreated())).get("id").asText();

        JsonNode told = pollKnowing(keys[1], "", 0);

        assertThat(told.get("prefetch").get("id").asText()).isEqualTo(planId);
        assertThat(told.get("prefetch").get("tag").asText()).isEqualTo("pr-93");
        // It is no order.
        assertThat(told.get("orders")).isEmpty();
        // The core does not wait for anything, and a deployer that does not say what it knows is not told.
        assertThat(pollKnowing(keys[0], "", 0).hasNonNull("prefetch")).isFalse();
        assertThat(poll(keys[1]).hasNonNull("prefetch")).isFalse();
    }

    @Test
    void aNewAnnouncementIsAnsweredAtOnceAndAKnownOneIsHeld() throws Exception {
        String[] keys = coreAndWorker();
        String planId = body(rawStart("pr-93").andExpect(status().isCreated())).get("id").asText();

        long asked = System.nanoTime();
        pollKnowing(keys[1], "", 20);
        assertThat(Duration.ofNanos(System.nanoTime() - asked)).isLessThan(Duration.ofSeconds(10));

        asked = System.nanoTime();
        JsonNode again = pollKnowing(keys[1], planId, 2);
        assertThat(Duration.ofNanos(System.nanoTime() - asked)).isGreaterThanOrEqualTo(Duration.ofSeconds(2));
        // The announcement still stands, so the answer still has it.
        assertThat(again.get("prefetch").get("id").asText()).isEqualTo(planId);
    }

    @Test
    void theAnnouncementEndsWhenTheWorkerGetsItsOrderOrNeverWill() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode first = body(rawStart("pr-93").andExpect(status().isCreated()));
        report(keys[0], snapshot(step(first, "dev-core").get("id").asText(), "done", "succeeded", "now running pr-93"));

        JsonNode ordered = pollKnowing(keys[1], first.get("id").asText(), 0);

        assertThat(ordered.get("orders")).hasSize(1);
        assertThat(ordered.hasNonNull("prefetch")).isFalse();
        String workerStep = step(first, "dev-worker").get("id").asText();
        report(keys[1], snapshot(workerStep, "done", "succeeded", "now running pr-93"));

        JsonNode second = body(rawStart("pr-94").andExpect(status().isCreated()));
        report(keys[0], snapshot(step(second, "dev-core").get("id").asText(), "done", "failed", "port is taken"));

        assertThat(pollKnowing(keys[1], "", 0).hasNonNull("prefetch")).isFalse();
    }

    @Test
    void aPlanThatHasBeenSilentTooLongAnnouncesNothing() throws Exception {
        String[] keys = coreAndWorker();
        rawStart("pr-93").andExpect(status().isCreated());
        jdbc.update("UPDATE deployment_plans SET last_activity_at = now() - interval '2 hours'");

        assertThat(pollKnowing(keys[1], "", 0).hasNonNull("prefetch")).isFalse();
    }

    /** A report that says only how an early download stands, as a node manager sends it. */
    private void reportDownload(String key, String announced, String state, String message) throws Exception {
        mvc.perform(post("/deployments/deployer/report")
                .header("Authorization", "Bearer " + key)
                .contentType("application/json")
                .content(json.writeValueAsString(Map.of(
                    "deployments", List.of(),
                    "early_download", Map.of("id", announced, "state", state, "message", message)))))
            .andExpect(status().isOk());
    }

    @Test
    void aWaitingWorkerShowsHowItsEarlyDownloadStands() throws Exception {
        String[] keys = coreAndWorker();
        String planId = body(rawStart("pr-93").andExpect(status().isCreated())).get("id").asText();
        jdbc.update("UPDATE deployment_plans SET last_activity_at = now() - interval '2 hours'");

        reportDownload(keys[1], planId, "downloading", "");

        JsonNode worker = step(plan(planId), "dev-worker");
        assertThat(worker.get("status").asText()).isEqualTo("waiting");
        assertThat(worker.get("details").get("early_download").get("state").asText()).isEqualTo("downloading");

        reportDownload(keys[1], planId, "failed", "manifest unknown");

        JsonNode download = step(plan(planId), "dev-worker").get("details").get("early_download");
        assertThat(download.get("state").asText()).isEqualTo("failed");
        assertThat(download.get("message").asText()).isEqualTo("manifest unknown");
        // It is no sign of life: a plan that is silent stays silent.
        assertThat(jdbc.queryForObject(
            "SELECT count(*) FROM deployment_plans WHERE last_activity_at < now() - interval '1 hour'", Integer.class))
            .isEqualTo(1);
    }

    @Test
    void theEarlyDownloadStaysOnTheStepUntilTheDeploymentGoesOn() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String planId = plan.get("id").asText();
        String workerId = step(plan, "dev-worker").get("id").asText();
        report(keys[0], snapshot(step(plan, "dev-core").get("id").asText(), "done", "succeeded", "now running pr-93"));

        // The core ended while the download still ran: the worker takes its order and waits for the download.
        reportDownload(keys[1], planId, "downloading", "");
        report(keys[1], snapshot(workerId, "queued", null, ""));

        assertThat(step(plan(planId), "dev-worker").get("details").get("early_download").get("state").asText())
            .isEqualTo("downloading");

        report(keys[1], snapshot(workerId, "pulling", null, ""));
        // A step that runs says more itself, so a late word about the download changes nothing.
        reportDownload(keys[1], planId, "downloaded", "");

        assertThat(step(plan(planId), "dev-worker").get("details").has("early_download")).isFalse();
    }

    @Test
    void anEarlyDownloadReportThatDoesNotFitChangesNothing() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String planId = plan.get("id").asText();

        reportDownload(keys[1], planId, "almost", "");
        reportDownload(keys[1], "no-plan-id", "downloaded", "");
        // The core speaks for its own step only.
        reportDownload(keys[0], planId, "downloaded", "");

        assertThat(step(plan(planId), "dev-worker").get("details")).isEmpty();

        report(keys[0], snapshot(step(plan, "dev-core").get("id").asText(), "done", "failed", "port is taken"));
        reportDownload(keys[1], planId, "downloaded", "");

        assertThat(step(plan(planId), "dev-worker").get("details")).isEmpty();
    }

    // ------------------------------------------------------------------ what a deployer may do

    @Test
    void aDeployerCannotReportOnTheStepOfAnotherDeployer() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String coreStepId = step(plan, "dev-core").get("id").asText();

        // The worker names the step of the core and says it succeeded. That would release the workers.
        report(keys[1], snapshot(coreStepId, "done", "succeeded", "faked"));

        JsonNode after = plan(plan.get("id").asText());
        assertThat(step(after, "dev-core").get("status").asText()).isEqualTo("ordered");
        assertThat(step(after, "dev-worker").get("status").asText()).isEqualTo("waiting");
    }

    @Test
    void aReportAboutAStepThatDoesNotExistIsTakenAndMakesNothing() throws Exception {
        String key = createDeployer("dev-core", "core").get("key").asText();
        String unknown = "3f2b6c1e-8d4a-4b7e-9c11-0a1b2c3d4e5f";

        JsonNode answer = report(key, snapshot(unknown, "pulling", null, ""));

        assertThat(answer.get("acked")).hasSize(1);
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_plans", Integer.class)).isZero();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_steps", Integer.class)).isZero();
    }

    // ------------------------------------------------------------------ silence

    @Test
    void aStepThatStaysSilentEndsAsTimedOutAndTheLateReportShowsTheRealResult() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String planId = plan.get("id").asText();
        String coreId = step(plan, "dev-core").get("id").asText();
        report(keys[0], snapshot(coreId, "swapping", null, ""));
        jdbc.update("UPDATE deployment_steps SET last_activity_at = now() - interval '2 hours' WHERE id = ?::uuid", coreId);

        int ended = reports.closeSilentSteps();

        assertThat(ended).isEqualTo(1);
        JsonNode timedOut = plan(planId);
        assertThat(timedOut.get("status").asText()).isEqualTo("failed");
        assertThat(step(timedOut, "dev-core").get("failure").asText()).isEqualTo("timed_out");
        assertThat(step(timedOut, "dev-worker").get("status").asText()).isEqualTo("cancelled");
        rawStart("pr-94").andExpect(status().isCreated());

        // The host did finish after all. The step shows it. The plan never released the workers.
        report(keys[0], snapshot(coreId, "done", "succeeded", "now running tag pr-93"));

        JsonNode corrected = plan(planId);
        assertThat(step(corrected, "dev-core").get("status").asText()).isEqualTo("succeeded");
        assertThat(step(corrected, "dev-worker").get("status").asText()).isEqualTo("cancelled");
        assertThat(corrected.get("status").asText()).isEqualTo("failed");
    }

    @Test
    void anOrderThatNobodyTakesEndsAsTimedOutToo() throws Exception {
        coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        jdbc.update("UPDATE deployment_steps SET last_activity_at = now() - interval '2 hours' WHERE status = 'ordered'");

        reports.closeSilentSteps();

        JsonNode ended = plan(plan.get("id").asText());
        assertThat(step(ended, "dev-core").get("message").asText()).contains("did not take the order");
    }

    @Test
    void anOrderThatIsTooOldIsNotHandedOutBeforeTheSweepEndsIt() throws Exception {
        String[] keys = coreAndWorker();
        body(rawStart("pr-93").andExpect(status().isCreated()));
        jdbc.update("UPDATE deployment_steps SET last_activity_at = now() - interval '2 hours' WHERE status = 'ordered'");

        assertThat(poll(keys[0]).get("orders")).isEmpty();
    }

    @Test
    void aReportAfterALongOutageClosesTheStalePlanBeforeItCanReleaseTheWorkers() throws Exception {
        String[] keys = coreAndWorker();
        JsonNode plan = body(rawStart("pr-93").andExpect(status().isCreated()));
        String coreId = step(plan, "dev-core").get("id").asText();
        jdbc.update("UPDATE deployment_steps SET last_activity_at = now() - interval '2 hours' WHERE id = ?::uuid", coreId);

        report(keys[0], snapshot(coreId, "done", "succeeded", "now running tag pr-93"));

        JsonNode ended = plan(plan.get("id").asText());
        assertThat(step(ended, "dev-worker").get("status").asText()).isEqualTo("cancelled");
        assertThat(poll(keys[1]).get("orders")).isEmpty();
    }

    // ------------------------------------------------------------------ history

    @Test
    void theHistoryListsTheLatestPlans() throws Exception {
        coreAndWorker();
        JsonNode first = body(rawStart("pr-93").andExpect(status().isCreated()));
        mvc.perform(post("/deployments/plans/" + first.get("id").asText() + "/abandon").with(TestJwt.logosAdmin()));
        rawStart("pr-94").andExpect(status().isCreated());

        List<String> tags = new ArrayList<>();
        for (JsonNode plan : body(mvc.perform(get("/deployments/plans").with(TestJwt.logosAdmin()))
                .andExpect(status().isOk()))) {
            tags.add(plan.get("tag").asText());
        }

        assertThat(tags).containsExactly("pr-94", "pr-93");
    }

    // ------------------------------------------------------------------ builds

    @Test
    void theBuildListNamesTheCommitsOfTheBuilds() throws Exception {
        String sha = "c".repeat(40);
        when(github.mainRuns()).thenReturn(List.of(new GitHubBuildSource.Run(
            sha, "Tune the cache", Instant.parse("2026-11-28T08:00:00Z"), Instant.parse("2026-11-28T08:00:05Z"),
            List.of())));
        when(github.imageExists(sha)).thenReturn(true);

        mvc.perform(get("/deployments/builds").param("refresh", "true").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.builds[0].tag").value(sha))
            .andExpect(jsonPath("$.builds[0].sha").value(sha))
            .andExpect(jsonPath("$.builds[0].title").value("Tune the cache"))
            .andExpect(jsonPath("$.builds[0].committed_at").value("2026-11-28T08:00:00Z"))
            .andExpect(jsonPath("$.builds[0].pull_request").value(nullValue()))
            .andExpect(jsonPath("$.error").value(nullValue()));
    }

    @Test
    void aPlanForAMovingTagDeploysTheCommitOfItsNewestBuild() throws Exception {
        String[] keys = coreAndWorker();
        String sha = "d".repeat(40);
        when(github.pullRequestRuns()).thenReturn(List.of(new GitHubBuildSource.Run(
            sha, "Draw the picker", Instant.parse("2026-11-28T09:00:00Z"), Instant.parse("2026-11-28T09:00:05Z"),
            List.of(95))));
        when(github.imageExists("pr-95-" + sha)).thenReturn(true);

        JsonNode plan = body(rawStart("pr-95").andExpect(status().isCreated()));

        assertThat(plan.get("tag").asText()).isEqualTo("pr-95-" + sha);
        assertThat(poll(keys[0]).get("orders").get(0).get("tag").asText()).isEqualTo("pr-95-" + sha);
    }
}
