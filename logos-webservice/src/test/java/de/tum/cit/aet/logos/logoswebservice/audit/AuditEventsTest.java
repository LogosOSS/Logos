package de.tum.cit.aet.logos.logoswebservice.audit;

import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.SHA;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.abandon;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.peerDeployment;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.plan;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.step;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.syncState;
import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.tuple;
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

import jakarta.servlet.ServletException;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.audit.peer.AuditPeerProperties;
import de.tum.cit.aet.logos.logoswebservice.audit.peer.AuditPeers;
import de.tum.cit.aet.logos.logoswebservice.audit.peer.PeerDeploymentStore;

/**
 * The Audit Log: one history of the permission changes, the deployments of this environment and the copy of the
 * deployments of other environments. The rows are written straight into the tables with fixed times, so that the order,
 * the pages and the filters are exact; the triggers that record permission changes are covered by
 * {@link PermissionAuditLogTest}.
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
    "DELETE FROM peer_deployments",
    "DELETE FROM peer_sync_state",
    "DELETE FROM users WHERE id = 1099",
}, executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class AuditEventsTest {

    private static final String ENVIRONMENT = "logos-dev.example.org";
    /** Another environment, by the host name of the address that this one reads. */
    private static final String PEER = "logos-test.example.org";
    private static final String PEER_URL = "https://" + PEER + "/api";
    private static final Instant T0 = Instant.parse("2026-11-30T09:00:00Z");
    private static final Instant T1 = Instant.parse("2026-12-01T10:00:00Z");
    private static final Instant T2 = Instant.parse("2026-12-02T09:00:00Z");
    private static final Instant T3 = Instant.parse("2026-12-03T09:00:00Z");
    /** Far above anything that the sequence of the table reaches in a test run. */
    private static final long FIRST_PERMISSION_ID = 9_000_001L;

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired NamedParameterJdbcTemplate namedJdbc;
    @Autowired PeerDeploymentStore peerStore;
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
        UUID failed = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, null, T0, T0.plusSeconds(60));
        step(jdbc, failed, 1, "dev-worker", "failed", "pull_failed", "no space left on device\nthe log follows");
        permission(FIRST_PERMISSION_ID, T1, 1002, "app_admin", "grant", "direct");
        plan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2.plusSeconds(300));
        plan(jdbc, 3, "pr-93-" + SHA, "running", "Tobias Wasner", 1003, ENVIRONMENT, T3, null);

        mvc.perform(get("/admin/audit-events").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(4))
            .andExpect(jsonPath("$.next_cursor").value(nullValue()))
            // The newest is the running deployment of a pull request.
            .andExpect(jsonPath("$.events[0].type").value("deployment"))
            .andExpect(jsonPath("$.events[0].source").value("local"))
            .andExpect(jsonPath("$.events[0].occurred_at").value("2026-12-03T09:00:00Z"))
            .andExpect(jsonPath("$.events[0].actor.user_id").value(1003))
            .andExpect(jsonPath("$.events[0].actor.name").value("Tobias Wasner"))
            .andExpect(jsonPath("$.events[0].deployment.number").value(3))
            .andExpect(jsonPath("$.events[0].deployment.tag").value("pr-93-" + SHA))
            .andExpect(jsonPath("$.events[0].deployment.commit").value(SHA))
            .andExpect(jsonPath("$.events[0].deployment.build.kind").value("pull_request"))
            .andExpect(jsonPath("$.events[0].deployment.build.pull_request").value(93))
            .andExpect(jsonPath("$.events[0].deployment.status").value("running"))
            .andExpect(jsonPath("$.events[0].deployment.environment").value(ENVIRONMENT))
            .andExpect(jsonPath("$.events[0].deployment.finished_at").value(nullValue()))
            .andExpect(jsonPath("$.events[0].deployment.link").value(nullValue()))
            .andExpect(jsonPath("$.events[0].permission").doesNotExist())
            .andExpect(jsonPath("$.events[1].deployment.status").value("succeeded"))
            .andExpect(jsonPath("$.events[1].deployment.finished_at").value("2026-12-02T09:05:00Z"))
            .andExpect(jsonPath("$.events[1].deployment.failure").value(nullValue()))
            // A permission change sits among them by its time, with the name that Logos holds of its user.
            .andExpect(jsonPath("$.events[2].type").value("permission"))
            .andExpect(jsonPath("$.events[2].source").value("local"))
            .andExpect(jsonPath("$.events[2].actor.user_id").value(1002))
            .andExpect(jsonPath("$.events[2].actor.name").value("Admin User"))
            .andExpect(jsonPath("$.events[2].actor.role").value("app_admin"))
            .andExpect(jsonPath("$.events[2].permission.id").value(FIRST_PERMISSION_ID))
            .andExpect(jsonPath("$.events[2].permission.action").value("grant"))
            .andExpect(jsonPath("$.events[2].permission.team_name").value("test-team"))
            .andExpect(jsonPath("$.events[2].deployment").doesNotExist())
            // A deployment from before the host name was recorded has none. It names the step that failed.
            .andExpect(jsonPath("$.events[3].deployment.status").value("failed"))
            .andExpect(jsonPath("$.events[3].deployment.environment").value(nullValue()))
            .andExpect(jsonPath("$.events[3].deployment.failure").value("pull_failed"))
            .andExpect(jsonPath("$.events[3].deployment.failed_deployer").value("dev-worker"))
            .andExpect(jsonPath("$.events[3].deployment.failure_message").value("no space left on device"))
            .andExpect(jsonPath("$.events[3].deployment.abandoned_by").value(nullValue()));
    }

    @Test
    void aDeploymentTellsWhereItsBuildComesFrom() throws Exception {
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T0, T0);
        plan(jdbc, 2, "pr-93-" + SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T1, T1);
        plan(jdbc, 3, "1.0.2", "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        plan(jdbc, 4, "latest", "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T3, T3);
        plan(jdbc, 5, "pr-93", "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T3.plusSeconds(1), T3.plusSeconds(1));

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
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, ENVIRONMENT, T1, T1.plusSeconds(60));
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
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, ENVIRONMENT, T1, T1);
        step(jdbc, plan, 1, "worker-a", "failed", "internal_error", "x".repeat(500) + "\nsecond line");
        UUID blank = plan(jdbc, 2, SHA, "failed", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        step(jdbc, blank, 1, "worker-a", "failed", "internal_error", "  ");

        JsonNode events = read("").get("events");

        assertThat(events.get(1).get("deployment").get("failure_message").asText()).isEqualTo("x".repeat(200) + "…");
        // A step without a message still names its deployer and the failure.
        assertThat(events.get(0).get("deployment").get("failure_message").isNull()).isTrue();
        assertThat(events.get(0).get("deployment").get("failure").asText()).isEqualTo("internal_error");
    }

    @Test
    void anAbandonedPlanNamesTheAdminAndNeedsNoFailedStep() throws Exception {
        UUID plan = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, ENVIRONMENT, T1, T1.plusSeconds(60));
        step(jdbc, plan, 0, "dev-core", "cancelled", null, "Not started: the plan was abandoned by Casey Test.");
        abandon(jdbc, plan, "Casey Test");

        JsonNode deployment = read("").get("events").get(0).get("deployment");

        assertThat(deployment.get("status").asText()).isEqualTo("failed");
        assertThat(deployment.get("abandoned_by").asText()).isEqualTo("Casey Test");
        assertThat(deployment.get("failure").isNull()).isTrue();
        assertThat(deployment.get("failed_deployer").isNull()).isTrue();
        assertThat(deployment.get("failure_message").isNull()).isTrue();
    }

    @Test
    void aPermissionChangeNamesItsUserAsTheApplicationDoes() throws Exception {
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
        // The request has updated the name of its user from the token, so the name is the one that the user has now.
        String name = jdbc.queryForObject("SELECT btrim(prename || ' ' || name) FROM users WHERE id = 1002",
            String.class);
        assertThat(events.get(1).get("actor").get("user_id").asInt()).isEqualTo(1002);
        assertThat(events.get(1).get("actor").get("name").asText()).isNotBlank().isEqualTo(name);
        assertThat(events.get(1).get("actor").get("role").asText()).isEqualTo("app_admin");
    }

    @Test
    void aUserWithoutANameShowsTheUserName() throws Exception {
        jdbc.update("INSERT INTO users (id, username, prename, name, role) VALUES (1099, 'nameless', '', '', "
            + "'app_developer')");
        permission(FIRST_PERMISSION_ID, T1, 1099, "app_developer", "grant", "direct");

        mvc.perform(get("/admin/audit-events").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events[0].actor.name").value("nameless"));
    }

    @Test
    void aChangeOfAUserWhoIsGoneStaysInTheHistory() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1005, "logos_admin", "grant", "direct");
        jdbc.update("DELETE FROM users WHERE id = 1005");

        mvc.perform(get("/admin/audit-events").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(1))
            .andExpect(jsonPath("$.events[0].actor.user_id").value(1005))
            .andExpect(jsonPath("$.events[0].actor.name").value(nullValue()))
            .andExpect(jsonPath("$.events[0].actor.role").value("logos_admin"));
    }

    // ------------------------------------------------------------------ the copy of other environments

    @Test
    void aCopyOfAnotherEnvironmentShowsItsHostItsInitiatorAndNoUserId() throws Exception {
        UUID failed = UUID.randomUUID();
        jdbc.update("""
            INSERT INTO peer_deployments (peer, remote_id, number, tag, status, initiator, abandoned_by, failure,
                failed_deployer, failure_message, created_at, finished_at)
            VALUES (?, ?, 7, ?, 'failed', 'Casey Test', NULL, 'pull_failed', 'worker-a', 'the pull failed', ?, ?)""",
            PEER, failed, "pr-93-" + SHA, Timestamp.from(T2), Timestamp.from(T2.plusSeconds(90)));

        mvc.perform(get("/admin/audit-events").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.events.length()").value(1))
            .andExpect(jsonPath("$.events[0].type").value("deployment"))
            .andExpect(jsonPath("$.events[0].source").value(PEER))
            .andExpect(jsonPath("$.events[0].occurred_at").value("2026-12-02T09:00:00Z"))
            .andExpect(jsonPath("$.events[0].actor.user_id").value(nullValue()))
            .andExpect(jsonPath("$.events[0].actor.name").value("Casey Test"))
            .andExpect(jsonPath("$.events[0].deployment.id").value(failed.toString()))
            .andExpect(jsonPath("$.events[0].deployment.number").value(7))
            .andExpect(jsonPath("$.events[0].deployment.environment").value(PEER))
            // The settings of the application give it no name, so the page shows the host.
            .andExpect(jsonPath("$.events[0].deployment.environment_name").value(nullValue()))
            .andExpect(jsonPath("$.events[0].deployment.build.kind").value("pull_request"))
            .andExpect(jsonPath("$.events[0].deployment.build.pull_request").value(93))
            .andExpect(jsonPath("$.events[0].deployment.commit").value(SHA))
            .andExpect(jsonPath("$.events[0].deployment.failure").value("pull_failed"))
            .andExpect(jsonPath("$.events[0].deployment.failed_deployer").value("worker-a"))
            .andExpect(jsonPath("$.events[0].deployment.failure_message").value("the pull failed"))
            .andExpect(jsonPath("$.events[0].deployment.finished_at").value("2026-12-02T09:01:30Z"))
            // No address is set for it in this environment, so the page has nowhere to link to.
            .andExpect(jsonPath("$.events[0].deployment.link").value(nullValue()));
    }

    @Test
    void aCopyLinksToItsDeploymentOnlyWhileItsAddressIsSet() {
        long copy = peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T2, T2);
        UUID remote = jdbc.queryForObject("SELECT remote_id FROM peer_deployments WHERE id = ?", UUID.class, copy);
        AuditEventService configured = new AuditEventService(namedJdbc, peers(PEER_URL), peerStore);
        AuditEventService removed = new AuditEventService(namedJdbc, peers(), peerStore);

        // The address comes from the settings of this environment and not from what the other one sent.
        assertThat(configured.list(everything()).events().get(0).deployment().link())
            .isEqualTo("https://" + PEER + "/deployments/" + remote);
        assertThat(removed.list(everything()).events().get(0).deployment().link()).isNull();
    }

    @Test
    void theNamesComeFromTheSettingsOfThisEnvironmentAndTheHostsFromTheRows() {
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T3, T3);
        syncState(jdbc, "logos-gone.example.org", T1, T0, null);
        AuditPeers named = new AuditPeers(new AuditPeerProperties("",
            List.of(new AuditPeerProperties.Peer(PEER_URL, "t".repeat(32), "Test")), "Prod"));
        AuditEventService service = new AuditEventService(namedJdbc, named, peerStore);

        // A deployment keeps the host that it recorded. The name is the one that the settings give now.
        assertThat(service.list(everything()).events()).extracting(AuditEvents.Event::deployment)
            .extracting(AuditEvents.Deployment::environment, AuditEvents.Deployment::environmentName)
            .containsExactly(tuple(PEER, "Test"), tuple(ENVIRONMENT, "Prod"));
        AuditEvents.Sources sources = service.sources();
        assertThat(sources.name()).isEqualTo("Prod");
        // An environment that the settings no longer name has no name either.
        assertThat(sources.peers()).extracting(AuditEvents.PeerSource::id, AuditEvents.PeerSource::name)
            .containsExactly(tuple("logos-gone.example.org", null), tuple(PEER, "Test"));
    }

    @Test
    void theSourceKeepsThisEnvironmentOrOneOtherEnvironment() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T3, T3);
        peerDeployment(jdbc, "logos-other.example.org", 4, SHA, "succeeded", "Robin Test", T3, T3);

        // Another environment has no permission changes in this log, so its filter leaves them out.
        assertThat(keys(read("?source=local"))).containsExactly("d1", "p" + FIRST_PERMISSION_ID);
        assertThat(keys(read("?source=" + PEER))).hasSize(1);
        assertThat(sources(read("?source=" + PEER))).containsExactly(PEER);
        assertThat(sources(read("?source=logos-other.example.org"))).containsExactly("logos-other.example.org");
        assertThat(sources(read("?source=unknown.example.org"))).isEmpty();
        assertThat(sources(read(""))).containsExactlyInAnyOrder(PEER, "logos-other.example.org", "local", "local");
        assertThat(keys(read("?source=" + PEER + "&type=permission"))).isEmpty();
        assertThat(keys(read("?source=local&type=deployment"))).containsExactly("d1");
        // A filter on a team, key, model or provider names permissions, which another environment has none of.
        assertThat(keys(read("?team_id=2001&source=" + PEER))).isEmpty();
    }

    @Test
    void theSourcesAreTheOtherEnvironmentsThatAreSetAndTheOnesThatHaveCopies() throws Exception {
        syncState(jdbc, "logos-gone.example.org", T1, T0, "The other environment refused the token (401).");
        syncState(jdbc, PEER, T3, T3, null);
        AuditEventService service = new AuditEventService(namedJdbc, peers(PEER_URL, "https://logos-new.example.org/api"),
            peerStore);

        AuditEvents.Sources sources = service.sources();

        // One that was set once keeps its copies and its last error. One that is new has not been read yet.
        assertThat(sources.peers()).extracting(AuditEvents.PeerSource::id)
            .containsExactly("logos-gone.example.org", "logos-new.example.org", PEER);
        AuditEvents.PeerSource gone = sources.peers().get(0);
        assertThat(gone.configured()).isFalse();
        assertThat(gone.lastAttemptAt()).isEqualTo(T1);
        assertThat(gone.lastSuccessAt()).isEqualTo(T0);
        assertThat(gone.lastError()).isEqualTo("The other environment refused the token (401).");
        AuditEvents.PeerSource fresh = sources.peers().get(1);
        assertThat(fresh.configured()).isTrue();
        assertThat(fresh.lastAttemptAt()).isNull();
        assertThat(fresh.lastError()).isNull();
        AuditEvents.PeerSource known = sources.peers().get(2);
        assertThat(known.configured()).isTrue();
        assertThat(known.lastSuccessAt()).isEqualTo(T3);
        assertThat(known.lastError()).isNull();
    }

    @Test
    void theSourcesAreForLogosAdminsOnly() throws Exception {
        syncState(jdbc, PEER, T3, T3, null);

        mvc.perform(get("/admin/audit-events/sources").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.name").value(nullValue()))
            .andExpect(jsonPath("$.peers.length()").value(1))
            .andExpect(jsonPath("$.peers[0].id").value(PEER))
            .andExpect(jsonPath("$.peers[0].name").value(nullValue()))
            .andExpect(jsonPath("$.peers[0].configured").value(false))
            .andExpect(jsonPath("$.peers[0].last_success_at").value("2026-12-03T09:00:00Z"))
            .andExpect(jsonPath("$.peers[0].last_error").value(nullValue()));
        mvc.perform(get("/admin/audit-events/sources").with(TestJwt.adminUser())).andExpect(status().isForbidden());
        mvc.perform(get("/admin/audit-events/sources")).andExpect(status().isUnauthorized());
    }

    // ------------------------------------------------------------------ filters

    @Test
    void theTypeKeepsOneKind() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T3, T3);

        assertThat(types(read("?type=deployment"))).containsExactly("deployment", "deployment");
        assertThat(types(read("?type=permission"))).containsExactly("permission");
        assertThat(types(read(""))).containsExactly("deployment", "deployment", "permission");
    }

    @Test
    void aFilterOnATeamKeyModelOrProviderListsPermissionChangesOnly() throws Exception {
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        permission(FIRST_PERMISSION_ID + 1, T1.plusSeconds(1), 1003, "logos_admin", "grant", "direct", 3001, "provider",
            6001);
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T2, T2);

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
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T0, T0);
        plan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        plan(jdbc, 3, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T3, T3);
        peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T1, T1);

        // From is included, to is not.
        assertThat(keys(read("?from=" + T1 + "&to=" + T3))).containsExactly("d2", "p" + FIRST_PERMISSION_ID,
            "x7");
        assertThat(keys(read("?from=" + T3))).containsExactly("p" + (FIRST_PERMISSION_ID + 1), "d3");
        assertThat(keys(read("?to=" + T1))).containsExactly("d1");
        assertThat(keys(read("?to=2000-01-01T00:00:00Z"))).isEmpty();
    }

    // ------------------------------------------------------------------ pages

    @ParameterizedTest
    @ValueSource(ints = {1, 2, 3, 10})
    void pagesFollowEachOtherWithoutGapOrRepeatEvenWhenEntriesShareATime(int limit) throws Exception {
        // Entries of the same time go permission changes first, then deployments of this environment, then copies of
        // the deployments of other environments. The higher id goes first within a kind.
        permission(FIRST_PERMISSION_ID, T1, 1003, "logos_admin", "grant", "direct");
        permission(FIRST_PERMISSION_ID + 1, T1, 1003, "logos_admin", "revoke", "direct");
        permission(FIRST_PERMISSION_ID + 2, T3, 1003, "logos_admin", "grant", "direct");
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T1, T1);
        plan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        plan(jdbc, 3, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T3, T3);
        plan(jdbc, 4, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T3, T3);
        peerDeployment(jdbc, PEER, 10, SHA, "succeeded", "Casey Test", T1, T1);
        peerDeployment(jdbc, PEER, 11, SHA, "succeeded", "Casey Test", T3, T3);
        peerDeployment(jdbc, PEER, 12, SHA, "succeeded", "Casey Test", T3, T3);
        List<String> expected = List.of("p" + (FIRST_PERMISSION_ID + 2), "d4", "d3", "x12", "x11", "d2",
            "p" + (FIRST_PERMISSION_ID + 1), "p" + FIRST_PERMISSION_ID, "d1", "x10");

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
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T1, T1);
        plan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);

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
            "from=" + T2 + "&to=" + T2, "cursor=", "cursor=x", "cursor=1-3-3", "cursor=-1-0-1", "source=",
            "source=" + "a".repeat(256)}) {
            mvc.perform(get("/admin/audit-events?" + query).with(TestJwt.logosAdmin()))
                .andExpect(status().isBadRequest());
        }
        // MockMvc encodes a percent sign in an address again, so a name of blanks goes as a parameter.
        mvc.perform(get("/admin/audit-events").param("source", "   ").with(TestJwt.logosAdmin()))
            .andExpect(status().isBadRequest());
        mvc.perform(post("/admin/audit-events").with(TestJwt.logosAdmin())).andExpect(status().isMethodNotAllowed());
        mvc.perform(put("/admin/audit-events").with(TestJwt.logosAdmin())).andExpect(status().isMethodNotAllowed());
        mvc.perform(delete("/admin/audit-events").with(TestJwt.logosAdmin())).andExpect(status().isMethodNotAllowed());
    }

    // ------------------------------------------------------------------ history that must survive

    @Test
    void aConfigurationImportKeepsTheDeploymentHistoryAndTheCopies() throws Exception {
        UUID deployer = UUID.randomUUID();
        jdbc.update("INSERT INTO deployers (id, name, kind, key_hash) VALUES (?, 'dev-core', 'core', ?)",
            deployer, "a".repeat(64));
        UUID plan = plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, ENVIRONMENT, T2, T2);
        jdbc.update("""
            INSERT INTO deployment_steps (id, plan_id, position, kind, deployer_id, deployer_name, status)
            VALUES (?, ?, 0, 'core', ?, 'dev-core', 'succeeded')""", UUID.randomUUID(), plan, deployer);
        peerDeployment(jdbc, PEER, 7, SHA, "succeeded", "Casey Test", T3, T3);
        syncState(jdbc, PEER, T3, T3, null);

        // The import empties the tables of the configuration, the users and the providers, and everything that points at
        // them. The history of the deployments points at a user and at a deployer, but must not go with them.
        String exported = mvc.perform(post("/logosdb/export").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
            .andExpect(status().isOk()).andReturn().getResponse().getContentAsString();
        importConfiguration(exported);

        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_plans", Integer.class)).isEqualTo(1);
        assertThat(jdbc.queryForObject("SELECT count(*) FROM deployment_steps", Integer.class)).isEqualTo(1);
        assertThat(jdbc.queryForObject("""
            SELECT count(*) FROM pg_constraint
            WHERE contype = 'f'
              AND ((conrelid = 'deployment_plans'::regclass AND confrelid = 'users'::regclass)
                OR (conrelid = 'deployment_steps'::regclass AND confrelid = 'deployers'::regclass))
            """, Integer.class)).isZero();
        // A copy has no foreign key at all, so no truncate of another table reaches it.
        assertThat(jdbc.queryForObject("""
            SELECT count(*) FROM pg_constraint
            WHERE contype = 'f' AND conrelid IN ('peer_deployments'::regclass, 'peer_sync_state'::regclass)
            """, Integer.class)).isZero();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM peer_deployments", Integer.class)).isEqualTo(1);
        assertThat(jdbc.queryForObject("SELECT count(*) FROM peer_sync_state", Integer.class)).isEqualTo(1);
        assertThat(keys(read("?type=deployment"))).containsExactly("x7", "d1");
    }

    // ------------------------------------------------------------------ helpers

    /**
     * Imports an export. The import is one transaction that empties whole tables. A job that starts together with the
     * context (the refresh of prices and capabilities) can hold a lock on one of them, and PostgreSQL then ends one of
     * the two transactions with a deadlock. Nothing of the import is kept in that case, so it starts again.
     */
    private void importConfiguration(String exported) throws Exception {
        Object data = json.readValue(exported, Map.class).get("result");
        String body = json.writeValueAsString(Map.of("json_data", data));
        for (int attempt = 1; ; attempt++) {
            try {
                mvc.perform(post("/logosdb/import").with(TestJwt.logosAdmin())
                        .contentType("application/json").content(body))
                    .andExpect(status().isOk());
                return;
            } catch (ServletException e) {
                if (attempt == 3) {
                    throw e;
                }
            }
        }
    }

    private JsonNode read(String query) throws Exception {
        String body = mvc.perform(get("/admin/audit-events" + query).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andReturn().getResponse().getContentAsString();
        return json.readTree(body);
    }

    private static AuditEventService.Query everything() {
        return new AuditEventService.Query(null, null, null, null, null, null, null, null, null, 50);
    }

    private static AuditPeers peers(String... urls) {
        List<AuditPeerProperties.Peer> peers = new ArrayList<>();
        for (String url : urls) {
            peers.add(new AuditPeerProperties.Peer(url, "t".repeat(32), null));
        }
        return new AuditPeers(new AuditPeerProperties("", peers, null));
    }

    private static List<String> types(JsonNode page) {
        List<String> types = new ArrayList<>();
        page.get("events").forEach(event -> types.add(event.get("type").asText()));
        return types;
    }

    private static List<String> sources(JsonNode page) {
        List<String> sources = new ArrayList<>();
        page.get("events").forEach(event -> sources.add(event.get("source").asText()));
        return sources;
    }

    /** {@code p<id>} for a permission change, {@code d<number>} for a deployment and {@code x<number>} for a copy. */
    private static List<String> keys(JsonNode page) {
        List<String> keys = new ArrayList<>();
        for (JsonNode event : page.get("events")) {
            if ("permission".equals(event.get("type").asText())) {
                keys.add("p" + event.get("permission").get("id").asLong());
            } else {
                boolean local = "local".equals(event.get("source").asText());
                keys.add((local ? "d" : "x") + event.get("deployment").get("number").asLong());
            }
        }
        return keys;
    }

    private void permission(long id, Instant at, Integer actor, String role, String action, String cause) {
        permission(id, at, actor, role, action, cause, null, "model", 5001);
    }

    /** A change of the team test-team, or of one of its keys, to the model or provider that the target names. */
    private void permission(long id, Instant at, Integer actor, String role, String action, String cause,
                            Integer apiKeyId, String targetType, int targetId) {
        jdbc.update("""
            INSERT INTO permission_audit_log (id, occurred_at, actor_user_id, actor_role, team_id, team_name, api_key_id,
                scope_type, scope_id, scope_name, target_type, target_id, target_name, action, cause)
            VALUES (?, ?, ?, ?, 2001, 'test-team', ?, ?, ?, ?, ?, ?, 'target', ?, ?)""",
            id, Timestamp.from(at), actor, role, apiKeyId, apiKeyId == null ? "team" : "api_key",
            apiKeyId == null ? 2001 : apiKeyId, apiKeyId == null ? "test-team" : "dev key", targetType, targetId,
            action, cause);
    }
}
