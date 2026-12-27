package de.tum.cit.aet.logos.logoswebservice.audit;

import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.SHA;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.abandon;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.changedPlan;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.plan;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.step;
import static org.assertj.core.api.Assertions.assertThat;
import static org.hamcrest.Matchers.nullValue;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.delete;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import java.sql.Timestamp;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.stream.Stream;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.Arguments;
import org.junit.jupiter.params.provider.MethodSource;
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

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.ExportImport;
import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;

/**
 * The Audit Log: one history of the permission changes and the deployments that changed something. The rows are written
 * straight into the tables with fixed times, so that the order, the pages and the filters are exact; the triggers that
 * record permission changes are covered by {@link PermissionAuditLogTest}.
 */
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
@Sql(statements = {
    "DELETE FROM deployment_steps",
    "DELETE FROM deployment_plans",
    "DELETE FROM deployers",
}, executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class AuditEventsTest {

    private static final Instant T0 = Instant.parse("2026-11-30T09:00:00Z");
    private static final Instant T1 = Instant.parse("2026-12-01T10:00:00Z");
    private static final Instant T2 = Instant.parse("2026-12-02T09:00:00Z");
    private static final Instant T3 = Instant.parse("2026-12-03T09:00:00Z");
    /** Far above anything that the sequence of the table reaches in a test run. */
    private static final long FIRST_PERMISSION_ID = 9_000_001L;

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired ObjectMapper json;
    @MockitoBean JwtDecoder jwtDecoder;

    @BeforeEach
    void clearHistory() {
        jdbc.update("DELETE FROM permission_audit_log");
        AuditFixtures.clearDeployments(jdbc);
    }

    // ------------------------------------------------------------------ order and content

    @Test
    void permissionChangesAndDeploymentsShareOneHistoryNewestFirst() throws Exception {
        // The core got the new version and a worker could not pull it: the deployment changed something and failed.
        UUID failed = changedPlan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, T0, T0.plusSeconds(60));
        step(jdbc, failed, 1, "dev-worker", "failed", "pull_failed", "no space left on device\nthe log follows", "pulling");
        permission(FIRST_PERMISSION_ID, T1, 1002, "app_admin", "grant", "direct");
        changedPlan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2.plusSeconds(300));
        UUID running = changedPlan(jdbc, 3, "pr-93-" + SHA, "running", "Tobias Wasner", 1003, T3, null);
        step(jdbc, running, 1, "dev-worker", "running", null, null, "pulling");

        mvc.perform(get("/admin/audit-events").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(4))
            .andExpect(jsonPath("$.next_cursor").value(nullValue()))
            // The newest is the running deployment of a pull request.
            .andExpect(jsonPath("$.events[0].type").value("deployment"))
            .andExpect(jsonPath("$.events[0].occurred_at").value("2026-12-03T09:00:00Z"))
            .andExpect(jsonPath("$.events[0].actor.user_id").value(1003))
            .andExpect(jsonPath("$.events[0].actor.name").value("Tobias Wasner"))
            .andExpect(jsonPath("$.events[0].deployment.number").value(3))
            .andExpect(jsonPath("$.events[0].deployment.tag").value("pr-93-" + SHA))
            .andExpect(jsonPath("$.events[0].deployment.commit").value(SHA))
            .andExpect(jsonPath("$.events[0].deployment.build.kind").value("pull_request"))
            .andExpect(jsonPath("$.events[0].deployment.build.pull_request").value(93))
            .andExpect(jsonPath("$.events[0].deployment.status").value("running"))
            .andExpect(jsonPath("$.events[0].deployment.finished_at").value(nullValue()))
            .andExpect(jsonPath("$.events[0].permission").doesNotExist())
            .andExpect(jsonPath("$.events[1].deployment.status").value("succeeded"))
            .andExpect(jsonPath("$.events[1].deployment.finished_at").value("2026-12-02T09:05:00Z"))
            .andExpect(jsonPath("$.events[1].deployment.failure").value(nullValue()))
            // A permission change sits among them by its time, with the name that Logos holds of its user.
            .andExpect(jsonPath("$.events[2].type").value("permission"))
            .andExpect(jsonPath("$.events[2].actor.user_id").value(1002))
            .andExpect(jsonPath("$.events[2].actor.name").value("Admin User"))
            .andExpect(jsonPath("$.events[2].actor.role").value("app_admin"))
            .andExpect(jsonPath("$.events[2].permission.id").value(FIRST_PERMISSION_ID))
            .andExpect(jsonPath("$.events[2].permission.action").value("grant"))
            .andExpect(jsonPath("$.events[2].permission.team_name").value("test-team"))
            .andExpect(jsonPath("$.events[2].deployment").doesNotExist())
            // The oldest failed and names the step that failed.
            .andExpect(jsonPath("$.events[3].deployment.status").value("failed"))
            .andExpect(jsonPath("$.events[3].deployment.failure").value("pull_failed"))
            .andExpect(jsonPath("$.events[3].deployment.failed_deployer").value("dev-worker"))
            .andExpect(jsonPath("$.events[3].deployment.failure_message").value("no space left on device"))
            .andExpect(jsonPath("$.events[3].deployment.abandoned_by").value(nullValue()));
    }

    @Test
    void aDeploymentTellsWhereItsBuildComesFrom() throws Exception {
        changedPlan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T0, T0);
        changedPlan(jdbc, 2, "pr-93-" + SHA, "succeeded", "Tobias Wasner", 1003, T1, T1);
        changedPlan(jdbc, 3, "1.0.2", "succeeded", "Tobias Wasner", 1003, T2, T2);
        changedPlan(jdbc, 4, "latest", "succeeded", "Tobias Wasner", 1003, T3, T3);
        changedPlan(jdbc, 5, "pr-93", "succeeded", "Tobias Wasner", 1003, T3.plusSeconds(1), T3.plusSeconds(1));

        // The kind of the build, its pull request, and the commit, which only a build of a commit names.
        Map<String, String> builds = new LinkedHashMap<>();
        for (JsonNode event : read("").get("events")) {
            JsonNode deployment = event.get("deployment");
            JsonNode build = deployment.get("build");
            builds.put(deployment.get("tag").asText(),
                build.get("kind").asText() + "/" + build.get("pull_request").asText() + "/" + deployment.get("commit").asText());
        }

        assertThat(builds).containsEntry(SHA, "main/null/" + SHA)
            .containsEntry("pr-93-" + SHA, "pull_request/93/" + SHA)
            .containsEntry("1.0.2", "release/null/null")
            .containsEntry("latest", "moving/null/null")
            .containsEntry("pr-93", "moving/null/null")
            .hasSize(5);
    }

    @Test
    void aFailedDeploymentNamesTheFirstStepThatFailed() throws Exception {
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, T1, T1.plusSeconds(60));
        step(jdbc, plan, 0, "dev-core", "succeeded", null, "now running");
        step(jdbc, plan, 3, "worker-c", "failed", "swap_failed", "swap failed");
        step(jdbc, plan, 2, "worker-b", "rolled_back", "verify_failed", "the new lane did not answer\nrolled back");
        step(jdbc, plan, 1, "worker-a", "succeeded", null, "now running");

        JsonNode deployment = read("").get("events").get(0).get("deployment");

        // The step that comes first in the order of the plan explains it, not the one that failed first in time.
        assertThat(deployment.get("failed_deployer").asText()).isEqualTo("worker-b");
        assertThat(deployment.get("failure").asText()).isEqualTo("verify_failed");
        assertThat(deployment.get("failure_message").asText()).isEqualTo("the new lane did not answer");
    }

    @Test
    void aLongMessageIsCutToItsFirstLineAndTwoHundredCharacters() throws Exception {
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, T1, T1);
        step(jdbc, plan, 1, "worker-a", "failed", "internal_error", "x".repeat(500) + "\nsecond line", "swapping");
        UUID blank = plan(jdbc, 2, SHA, "failed", "Tobias Wasner", 1003, T2, T2);
        step(jdbc, blank, 1, "worker-a", "failed", "internal_error", "  ", "swapping");

        JsonNode events = read("").get("events");

        assertThat(events.get(1).get("deployment").get("failure_message").asText()).isEqualTo("x".repeat(200) + "…");
        // A step without a message still names its deployer and the failure.
        assertThat(events.get(0).get("deployment").get("failure_message").isNull()).isTrue();
        assertThat(events.get(0).get("deployment").get("failure").asText()).isEqualTo("internal_error");
    }

    @Test
    void anAbandonedPlanNamesTheAdminAndNeedsNoFailedStep() throws Exception {
        // The core got the new version, then the admin abandoned the plan before the worker started.
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, T1, T1.plusSeconds(60));
        step(jdbc, plan, 0, "dev-core", "succeeded", null, "now running");
        step(jdbc, plan, 1, "dev-worker", "cancelled", null, "Not started: the plan was abandoned by Casey Test.");
        abandon(jdbc, plan, "Casey Test");

        JsonNode deployment = read("").get("events").get(0).get("deployment");

        assertThat(deployment.get("status").asText()).isEqualTo("failed");
        assertThat(deployment.get("abandoned_by").asText()).isEqualTo("Casey Test");
        assertThat(deployment.get("failure").isNull()).isTrue();
        assertThat(deployment.get("failed_deployer").isNull()).isTrue();
        assertThat(deployment.get("failure_message").isNull()).isTrue();
    }

    @Test
    void aPermissionChangeCarriesTheNameOfItsUser() throws Exception {
        mvc.perform(put("/admin/teams/2001/model-permissions").with(TestJwt.adminUser())
                .contentType("application/json").content("{\"model_ids\":[5001]}"))
            .andExpect(status().isOk());
        jdbc.update("INSERT INTO team_model_permissions VALUES (2001, 5002)");

        JsonNode events = read("").get("events");

        // The newest change is a migration of the database: no user, only the system.
        assertThat(events).hasSize(2);
        assertThat(events.get(0).get("actor").get("user_id").isNull()).isTrue();
        assertThat(events.get(0).get("actor").get("name").isNull()).isTrue();
        assertThat(events.get(0).get("actor").get("role").asText()).isEqualTo("system");
        // The request stored the name that its user had when it changed the permissions, first and last name.
        String name = jdbc.queryForObject("SELECT btrim(prename || ' ' || name) FROM users WHERE id = 1002",
            String.class);
        assertThat(events.get(1).get("actor").get("user_id").asInt()).isEqualTo(1002);
        assertThat(events.get(1).get("actor").get("name").asText()).isNotBlank().isEqualTo(name);
        assertThat(events.get(1).get("actor").get("role").asText()).isEqualTo("app_admin");
    }

    @Test
    void aChangeOfAUserWhoIsGoneKeepsTheNameOfTheUser() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1005, "logos_admin", "grant", "direct");
        jdbc.update("DELETE FROM users WHERE id = 1005");

        mvc.perform(get("/admin/audit-events").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(1))
            .andExpect(jsonPath("$.events[0].actor.user_id").value(1005))
            .andExpect(jsonPath("$.events[0].actor.name").value("Manual User"))
            .andExpect(jsonPath("$.events[0].actor.role").value("logos_admin"));
    }

    @Test
    void aChangeShowsTheNameItWasStoredWithAndNeverTheNameOfTheUserWhoHasTheIdNow() throws Exception {
        // The user 1002 is Admin User now. These changes were made by the person who had the id before, and by someone
        // whose name was not recorded.
        permission(FIRST_PERMISSION_ID, T1, 1002, "Former Admin", "app_admin", "grant", "direct", null, "model", 5001);
        permission(FIRST_PERMISSION_ID + 1, T2, 1002, null, "app_admin", "grant", "direct", null, "model", 5002);

        JsonNode events = read("").get("events");

        assertThat(events).hasSize(2);
        assertThat(events.get(0).get("actor").get("user_id").asInt()).isEqualTo(1002);
        assertThat(events.get(0).get("actor").get("name").isNull()).isTrue();
        assertThat(events.get(1).get("actor").get("user_id").asInt()).isEqualTo(1002);
        assertThat(events.get(1).get("actor").get("name").asText()).isEqualTo("Former Admin");
    }

    // ------------------------------------------------------------------ which deployments are listed

    /** One step of a case: how it ended and the phases that its deployer went through. */
    private record Ended(String status, String failure, String... phases) {
    }

    private static Ended ended(String status, String failure, String... phases) {
        return new Ended(status, failure, phases);
    }

    private static Arguments ending(String name, boolean listed, String planStatus, Ended... steps) {
        return Arguments.of(name, listed, planStatus, List.of(steps));
    }

    /** The ways that a deployment can end, and whether the log lists it: only if a step changed something. */
    static Stream<Arguments> endings() {
        return Stream.of(
            // Nothing changed: not listed.
            ending("every step already ran the version", false, "succeeded",
                ended("unchanged", null, "pulling", "draining", "swapping", "verifying", "done"),
                ended("unchanged", null, "pulling", "draining", "done")),
            ending("the pull of the core failed, so the workers never started", false, "failed",
                ended("failed", "pull_failed", "pulling", "done"), ended("cancelled", null)),
            ending("the core already ran the version and a worker could not pull", false, "failed",
                ended("unchanged", null, "pulling", "swapping", "verifying", "done"),
                ended("failed", "pull_failed", "pulling", "done")),
            ending("the node never got its turn to drain", false, "failed",
                ended("unchanged", null, "pulling", "swapping", "verifying", "done"),
                ended("failed", "drain_blocked", "pulling", "draining", "done")),
            ending("the node did not drain in time", false, "failed",
                ended("failed", "drain_timeout", "pulling", "draining", "done")),
            ending("the orchestrator stopped answering after the cordon", false, "failed",
                ended("failed", "drain_unknown", "pulling", "draining", "done")),
            ending("the manager gave up before the swap", false, "failed",
                ended("failed", "internal_error", "pulling", "draining", "done")),
            ending("the deployer went silent while it pulled", false, "failed",
                ended("failed", "timed_out", "queued", "pulling")),
            ending("the deployer never took the order", false, "failed", ended("failed", "timed_out")),
            ending("the deployer refused the order", false, "failed", ended("failed", "rejected")),
            ending("a deployment that still runs has changed nothing yet", false, "running",
                ended("running", null, "pulling", "swapping")),
            // Something changed: listed, whatever came after.
            ending("the new version runs", true, "succeeded",
                ended("succeeded", null, "pulling", "swapping", "verifying", "done")),
            ending("the new version failed its checks and the previous one came back", true, "rolled_back",
                ended("unchanged", null, "pulling", "swapping", "verifying", "done"),
                ended("rolled_back", "verify_failed", "pulling", "draining", "swapping", "verifying", "rolling_back", "done")),
            ending("the swap failed", true, "failed",
                ended("failed", "swap_failed", "pulling", "draining", "swapping", "done")),
            ending("the checks failed and there was no previous version", true, "failed",
                ended("failed", "verify_failed", "swapping", "verifying", "done")),
            ending("the rollback failed too", true, "failed",
                ended("failed", "rollback_failed", "swapping", "verifying", "rolling_back", "done")),
            ending("the manager gave up after the swap", true, "failed",
                ended("failed", "internal_error", "pulling", "swapping", "done")),
            ending("the deployer went silent while it checked the new version", true, "failed",
                ended("failed", "timed_out", "pulling", "swapping", "verifying")),
            ending("the core already ran the version and a worker got the new one", true, "succeeded",
                ended("unchanged", null, "swapping", "verifying", "done"),
                ended("succeeded", null, "swapping", "verifying", "done")),
            ending("the core got the new version and a worker could not pull", true, "failed",
                ended("succeeded", null, "swapping", "verifying", "done"),
                ended("failed", "pull_failed", "pulling", "done")),
            ending("a deployment that still runs after its core got the new version", true, "running",
                ended("succeeded", null, "swapping", "verifying", "done"), ended("running", null, "pulling")));
    }

    @ParameterizedTest(name = "{0}")
    @MethodSource("endings")
    void aDeploymentIsListedOnlyIfAStepChangedSomething(String name, boolean listed, String planStatus,
                                                         List<Ended> steps) throws Exception {
        UUID plan = plan(jdbc, 1, SHA, planStatus, "Tobias Wasner", 1003, T1,
            "running".equals(planStatus) ? null : T1.plusSeconds(60));
        int position = 0;
        for (Ended ended : steps) {
            step(jdbc, plan, position, "deployer-" + position, ended.status(), ended.failure(), "a message",
                ended.phases());
            position++;
        }

        assertThat(keys(read("?type=deployment"))).as(name).isEqualTo(listed ? List.of("d1") : List.of());
    }

    @Test
    void aPlanThatWasAbandonedBeforeAnythingChangedIsNotListed() throws Exception {
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, T1, T1.plusSeconds(60));
        step(jdbc, plan, 0, "dev-core", "cancelled", null, "Not started: the plan was abandoned by Casey Test.");
        abandon(jdbc, plan, "Casey Test");

        assertThat(keys(read(""))).isEmpty();
    }

    @Test
    void aDeploymentAppearsInTheLogWhenItsFirstStepChangedSomething() throws Exception {
        UUID plan = plan(jdbc, 1, SHA, "running", "Tobias Wasner", 1003, T1, null);
        step(jdbc, plan, 0, "dev-core", "running", null, null, "pulling", "swapping");
        step(jdbc, plan, 1, "dev-worker", "waiting", null, null);
        assertThat(keys(read(""))).isEmpty();

        jdbc.update("UPDATE deployment_steps SET status = 'succeeded' WHERE plan_id = ? AND position = 0", plan);

        assertThat(keys(read(""))).containsExactly("d1");
        assertThat(read("").get("events").get(0).get("deployment").get("status").asText()).isEqualTo("running");
    }

    // ------------------------------------------------------------------ filters

    @Test
    void theTypeKeepsOneKind() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        changedPlan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2);

        assertThat(types(read("?type=deployment"))).containsExactly("deployment");
        assertThat(types(read("?type=permission"))).containsExactly("permission");
        assertThat(types(read(""))).containsExactly("deployment", "permission");
    }

    @Test
    void aFilterOnATeamKeyModelOrProviderListsPermissionChangesOnly() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        permission(FIRST_PERMISSION_ID + 1, T1.plusSeconds(1), 1003, "logos_admin", "grant", "direct", 3001, "provider",
            6001);
        changedPlan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2);

        // A deployment has no team, key, model or provider, so it matches none of them.
        assertThat(types(read("?team_id=2001"))).containsExactly("permission", "permission");
        assertThat(types(read("?api_key_id=3001"))).containsExactly("permission");
        assertThat(types(read("?model_id=5001"))).containsExactly("permission");
        assertThat(types(read("?provider_id=6001"))).containsExactly("permission");
        assertThat(types(read("?team_id=2002"))).isEmpty();
        assertThat(types(read("?type=deployment&team_id=2001"))).isEmpty();
    }

    @Test
    void theTimeRangeAppliesToAllKinds() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        permission(FIRST_PERMISSION_ID + 1, T3, 1003, "logos_admin", "revoke", "direct");
        changedPlan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T0, T0);
        changedPlan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2);
        changedPlan(jdbc, 3, SHA, "succeeded", "Tobias Wasner", 1003, T3, T3);

        // From is included, to is not.
        assertThat(keys(read("?from=" + T1 + "&to=" + T3))).containsExactly("d2", "p" + FIRST_PERMISSION_ID);
        assertThat(keys(read("?from=" + T3))).containsExactly("p" + (FIRST_PERMISSION_ID + 1), "d3");
        assertThat(keys(read("?to=" + T1))).containsExactly("d1");
        assertThat(keys(read("?to=2000-01-01T00:00:00Z"))).isEmpty();
    }

    // ------------------------------------------------------------------ pages

    @ParameterizedTest
    @ValueSource(ints = {1, 2, 3, 10})
    void pagesFollowEachOtherWithoutGapOrRepeatEvenWhenEntriesShareATime(int limit) throws Exception {
        // Entries of the same time go permission changes first, then deployments. The higher id goes first within a
        // kind.
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        permission(FIRST_PERMISSION_ID + 1, T1, 1003, "logos_admin", "revoke", "direct");
        permission(FIRST_PERMISSION_ID + 2, T3, 1003, "logos_admin", "grant", "direct");
        changedPlan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T1, T1);
        changedPlan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2);
        changedPlan(jdbc, 3, SHA, "succeeded", "Tobias Wasner", 1003, T3, T3);
        changedPlan(jdbc, 4, SHA, "succeeded", "Tobias Wasner", 1003, T3, T3);
        // Deployments that changed nothing are not in the log. They leave no gap in its pages, also at a shared time.
        UUID quiet = plan(jdbc, 5, SHA, "succeeded", "Tobias Wasner", 1003, T3, T3);
        step(jdbc, quiet, 0, "dev-core", "unchanged", null, "every service already runs this version");
        UUID failedPull = plan(jdbc, 6, SHA, "failed", "Tobias Wasner", 1003, T2, T2);
        step(jdbc, failedPull, 0, "dev-core", "failed", "pull_failed", "manifest unknown", "pulling");
        List<String> expected = List.of("p" + (FIRST_PERMISSION_ID + 2), "d4", "d3", "d2",
            "p" + (FIRST_PERMISSION_ID + 1), "p" + FIRST_PERMISSION_ID, "d1");

        assertThat(keys(read("?limit=200"))).containsExactlyElementsOf(expected);

        List<String> walked = new ArrayList<>();
        String cursor = null;
        int pages = 0;
        do {
            JsonNode page = read("?limit=" + limit + (cursor == null ? "" : "&cursor=" + cursor));
            walked.addAll(keys(page));
            cursor = page.get("next_cursor").isNull() ? null : page.get("next_cursor").asText();
            pages++;
            // The last page has the rest, and no further cursor. A page before it is full.
            assertThat(cursor == null ? keys(page).size() <= limit : keys(page).size() == limit).isTrue();
        } while (cursor != null && pages < 20);

        assertThat(walked).containsExactlyElementsOf(expected);
        assertThat(pages).isEqualTo((expected.size() + limit - 1) / limit);
    }

    @Test
    void aPageThatEndsTheHistoryExactlyHasNoCursor() throws Exception {
        changedPlan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T1, T1);
        changedPlan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2);

        mvc.perform(get("/admin/audit-events?limit=2").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(2))
            .andExpect(jsonPath("$.next_cursor").value(nullValue()));
    }

    // ------------------------------------------------------------------ access and input

    @Test
    void onlyLogosAdminsReadTheLog() throws Exception {
        mvc.perform(get("/admin/audit-events").with(TestJwt.testUser())).andExpect(status().isForbidden());
        mvc.perform(get("/admin/audit-events").with(TestJwt.adminUser())).andExpect(status().isForbidden());
        mvc.perform(get("/admin/audit-events").with(TestJwt.adminUser()).param("team_id", "2001"))
            .andExpect(status().isForbidden());
        mvc.perform(get("/admin/audit-events")).andExpect(status().isUnauthorized());
    }

    @Test
    void theLogRefusesInvalidQueriesAndAllWrites() throws Exception {
        for (String query : new String[] {"limit=0", "limit=201", "type=setting", "type=", "from=" + T2 + "&to=" + T1,
            "from=" + T2 + "&to=" + T2, "cursor=", "cursor=x", "cursor=1-3-3", "cursor=-1-0-1"}) {
            mvc.perform(get("/admin/audit-events?" + query).with(TestJwt.logosAdmin()))
                .andExpect(status().isBadRequest());
        }
        mvc.perform(post("/admin/audit-events").with(TestJwt.logosAdmin())).andExpect(status().isMethodNotAllowed());
        mvc.perform(put("/admin/audit-events").with(TestJwt.logosAdmin())).andExpect(status().isMethodNotAllowed());
        mvc.perform(delete("/admin/audit-events").with(TestJwt.logosAdmin())).andExpect(status().isMethodNotAllowed());
    }

    // ------------------------------------------------------------------ history that must survive

    @Test
    void aConfigurationImportKeepsTheDeploymentHistory() throws Exception {
        UUID deployer = UUID.randomUUID();
        jdbc.update("INSERT INTO deployers (id, name, kind, key_hash) VALUES (?, 'dev-core', 'core', ?)",
            deployer, "a".repeat(64));
        UUID plan = plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, T2, T2);
        jdbc.update("""
            INSERT INTO deployment_steps (id, plan_id, position, kind, deployer_id, deployer_name, status)
            VALUES (?, ?, 0, 'core', ?, 'dev-core', 'succeeded')""", UUID.randomUUID(), plan, deployer);

        // The import empties the tables of the configuration, the users and the providers, and everything that points at
        // them. The history of the deployments points at a user and at a deployer, but must not go with them.
        ExportImport.importData(mvc, json, ExportImport.export(mvc, json));

        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_plans", Integer.class)).isEqualTo(1);
        // A user id of the export can belong to another person, so the plan keeps only the name of its starter.
        assertThat(jdbc.queryForMap("SELECT initiator, initiator_user_id FROM deployment_plans"))
            .containsEntry("initiator", "Tobias Wasner").containsEntry("initiator_user_id", null);
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_steps", Integer.class)).isEqualTo(1);
        assertThat(jdbc.queryForObject("""
            SELECT count(*) FROM pg_constraint
            WHERE contype = 'f'
              AND ((conrelid = 'deployment_plans'::regclass AND confrelid = 'users'::regclass)
                OR (conrelid = 'deployment_steps'::regclass AND confrelid = 'deployers'::regclass))
            """, Integer.class)).isZero();
        assertThat(keys(read("?type=deployment"))).containsExactly("d1");
    }

    @Test
    void aConfigurationImportThatGivesIdsToOtherPeopleKeepsTheNamesOfThePermissionHistory() throws Exception {
        // Admin User (1002) grants access before the import.
        mvc.perform(put("/admin/teams/2001/model-permissions").with(TestJwt.adminUser())
                .contentType("application/json").content("{\"model_ids\":[5001]}"))
            .andExpect(status().isOk());
        Map<String, Object> data = ExportImport.export(mvc, json);
        String admin = displayName(user(data, 1002));
        String importer = displayName(user(data, 1003));
        // The import writes the users of the export with their ids. In this export, the ids of the admin and of the
        // Logos admin who runs the import belong to other people.
        rename(user(data, 1002), "Bob", "Replacement");
        rename(user(data, 1003), "Carol", "Replacement");

        ExportImport.importData(mvc, json, data);

        assertThat(jdbc.queryForObject("SELECT prename || ' ' || name FROM users WHERE id = 1002", String.class))
            .isEqualTo("Bob Replacement");
        // The import revokes the grant and grants it again, as the Logos admin who ran it. The people who made the
        // changes keep their names, and the people who have their ids now do not appear.
        JsonNode events = read("?type=permission").get("events");
        assertThat(events).hasSize(3);
        assertThat(actorNames(events)).containsExactly(importer, importer, admin);
        assertThat(events.get(0).get("actor").get("user_id").asInt()).isEqualTo(1003);
        assertThat(events.get(2).get("actor").get("user_id").asInt()).isEqualTo(1002);
    }

    // ------------------------------------------------------------------ helpers

    private JsonNode read(String query) throws Exception {
        String body = mvc.perform(get("/admin/audit-events" + query).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andReturn().getResponse().getContentAsString();
        return json.readTree(body);
    }

    private static List<String> types(JsonNode page) {
        List<String> types = new ArrayList<>();
        page.get("events").forEach(event -> types.add(event.get("type").asText()));
        return types;
    }

    /** {@code p<id>} for a permission change and {@code d<number>} for a deployment. */
    private static List<String> keys(JsonNode page) {
        List<String> keys = new ArrayList<>();
        for (JsonNode event : page.get("events")) {
            if ("permission".equals(event.get("type").asText())) {
                keys.add("p" + event.get("permission").get("id").asLong());
            } else {
                keys.add("d" + event.get("deployment").get("number").asLong());
            }
        }
        return keys;
    }

    /** A change of the team test-team, stored with the name that its user has now, as the application stores it. */
    private void permission(long id, Instant at, Integer actor, String role, String action, String cause) {
        permission(id, at, actor, role, action, cause, null, "model", 5001);
    }

    private void permission(long id, Instant at, Integer actor, String role, String action, String cause,
                            Integer apiKeyId, String targetType, int targetId) {
        permission(id, at, actor, currentName(actor), role, action, cause, apiKeyId, targetType, targetId);
    }

    /** A change of the team test-team, or of one of its keys, to the model or provider that the target names. */
    private void permission(long id, Instant at, Integer actor, String actorName, String role, String action,
                            String cause, Integer apiKeyId, String targetType, int targetId) {
        jdbc.update("""
            INSERT INTO permission_audit_log (id, occurred_at, actor_user_id, actor_name, actor_role, team_id,
                team_name, api_key_id, scope_type, scope_id, scope_name, target_type, target_id, target_name, action,
                cause)
            VALUES (?, ?, ?, ?, ?, 2001, 'test-team', ?, ?, ?, ?, ?, ?, 'target', ?, ?)""",
            id, Timestamp.from(at), actor, actorName, role, apiKeyId, apiKeyId == null ? "team" : "api_key",
            apiKeyId == null ? 2001 : apiKeyId, apiKeyId == null ? "test-team" : "dev key", targetType, targetId,
            action, cause);
    }

    /** The name of a user as the application stores it with a change: first and last name, else the user name. */
    private String currentName(Integer userId) {
        if (userId == null) {
            return null;
        }
        return jdbc.queryForList("""
            SELECT COALESCE(NULLIF(btrim(concat_ws(' ', prename, name)), ''), username) FROM users WHERE id = ?""",
            String.class, userId).stream().findFirst().orElse(null);
    }

    /** The row of a user in the data of an export. A test can change it before the import. */
    @SuppressWarnings("unchecked")
    private static Map<String, Object> user(Map<String, Object> data, int id) {
        return ((List<Map<String, Object>>) data.get("users")).stream()
            .filter(row -> ((Number) row.get("id")).intValue() == id).findFirst().orElseThrow();
    }

    private static void rename(Map<String, Object> user, String prename, String name) {
        user.put("prename", prename);
        user.put("name", name);
    }

    private static String displayName(Map<String, Object> user) {
        String full = (user.get("prename") + " " + user.get("name")).strip();
        return full.isEmpty() ? (String) user.get("username") : full;
    }

    private static List<String> actorNames(JsonNode events) {
        List<String> names = new ArrayList<>();
        events.forEach(event -> names.add(event.get("actor").get("name").asText()));
        return names;
    }
}
