package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.SHA;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.plan;
import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.step;
import static org.assertj.core.api.Assertions.assertThat;
import static org.hamcrest.Matchers.nullValue;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import java.sql.Timestamp;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.UUID;

import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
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
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.setup.MockMvcBuilders;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures;

/**
 * What an environment serves to another one that keeps a copy of its deployments. The caller is not a user: it shows
 * the token of this environment, which is not a JWT, so the feed depends on three places that let that through. A
 * request with the token and no user must reach the controller, and any other must not get a deployment.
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
    "logos.audit.peer-token=" + AuditFeedTest.TOKEN
})
class AuditFeedTest {

    static final String TOKEN = "feed-token-of-this-logos-0123456789ab";
    private static final String PATH = "/admin/audit-feed/deployments";
    private static final Instant T0 = Instant.parse("2026-11-30T09:00:00Z");
    private static final Instant T1 = Instant.parse("2026-12-01T10:00:00Z");
    private static final Instant T2 = Instant.parse("2026-12-02T09:00:00Z");

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired ObjectMapper json;
    @MockitoBean JwtDecoder jwtDecoder;

    @BeforeEach
    @AfterEach
    void clear() {
        AuditFixtures.clearDeployments(jdbc);
    }

    @Test
    void theHolderOfTheTokenReadsTheDeploymentsWithoutAUser() throws Exception {
        UUID failed = plan(jdbc, 1, SHA, "failed", "Tobias Wasner", 1003, "logos-dev.example.org", T0, T0.plusSeconds(60));
        step(jdbc, failed, 1, "worker-a", "failed", "pull_failed", "no space left on device\nthe log follows");
        UUID done = plan(jdbc, 2, "pr-93-" + SHA, "succeeded", "Casey Test", 1004, "logos-dev.example.org", T2,
            T2.plusSeconds(300));

        mvc.perform(get(PATH).header("Authorization", "Bearer " + TOKEN))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.deployments.length()").value(2))
            .andExpect(jsonPath("$.next_cursor").value(nullValue()))
            // The oldest change goes first, so that a reader that remembers where it stopped sees every change.
            .andExpect(jsonPath("$.deployments[0].id").value(failed.toString()))
            .andExpect(jsonPath("$.deployments[0].number").value(1))
            .andExpect(jsonPath("$.deployments[0].tag").value(SHA))
            .andExpect(jsonPath("$.deployments[0].status").value("failed"))
            .andExpect(jsonPath("$.deployments[0].initiator").value("Tobias Wasner"))
            .andExpect(jsonPath("$.deployments[0].failure").value("pull_failed"))
            .andExpect(jsonPath("$.deployments[0].failed_deployer").value("worker-a"))
            .andExpect(jsonPath("$.deployments[0].failure_message").value("no space left on device"))
            .andExpect(jsonPath("$.deployments[0].created_at").value("2026-11-30T09:00:00Z"))
            .andExpect(jsonPath("$.deployments[0].finished_at").value("2026-11-30T09:01:00Z"))
            .andExpect(jsonPath("$.deployments[0].last_activity_at").value("2026-11-30T09:00:00Z"))
            .andExpect(jsonPath("$.deployments[1].id").value(done.toString()))
            .andExpect(jsonPath("$.deployments[1].failure").value(nullValue()))
            .andExpect(jsonPath("$.deployments[1].abandoned_by").value(nullValue()));
    }

    @Test
    void anEntryHasNeitherAUserIdNorLogsNorStepsNorTheEnvironment() throws Exception {
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, "logos-dev.example.org", T0, T0);

        JsonNode entry = read("").get("deployments").get(0);
        List<String> keys = new ArrayList<>();
        entry.fieldNames().forEachRemaining(keys::add);

        // The other environment names the source itself. The user id belongs to the database of this environment only.
        assertThat(keys).containsExactlyInAnyOrder("id", "number", "tag", "status", "initiator", "abandoned_by", "failure",
            "failed_deployer", "failure_message", "created_at", "finished_at", "last_activity_at");
    }

    @Test
    void aRequestWithoutTheTokenOfThisEnvironmentGetsNothing() throws Exception {
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, null, T0, T0);

        mvc.perform(get(PATH)).andExpect(status().isUnauthorized());
        mvc.perform(get(PATH).header("Authorization", "Bearer")).andExpect(status().isUnauthorized());
        mvc.perform(get(PATH).header("Authorization", "Bearer wrong-token")).andExpect(status().isUnauthorized());
        mvc.perform(get(PATH).header("Authorization", "Bearer " + TOKEN + "x")).andExpect(status().isUnauthorized());
        mvc.perform(get(PATH).header("Authorization", "Basic " + TOKEN)).andExpect(status().isUnauthorized());
        mvc.perform(get(PATH).header("Authorization", TOKEN)).andExpect(status().isUnauthorized());
        // A Logos admin has a user, but not the token: the feed is not a page for people.
        mvc.perform(get(PATH).with(TestJwt.logosAdmin())).andExpect(status().isUnauthorized());
    }

    @Test
    void theNameOfTheSchemeOfTheHeaderMayBeWrittenInAnyCase() throws Exception {
        mvc.perform(get(PATH).header("Authorization", "bearer " + TOKEN)).andExpect(status().isOk());
        mvc.perform(get(PATH).header("Authorization", "BEARER  " + TOKEN + " ")).andExpect(status().isOk());
    }

    @Test
    void theFeedCannotBeWrittenTo() throws Exception {
        mvc.perform(post(PATH).header("Authorization", "Bearer " + TOKEN)).andExpect(status().is4xxClientError());
    }

    @ParameterizedTest
    @ValueSource(ints = {1, 2, 5})
    void pagesFollowEachOtherWithoutGapOrRepeatEvenWhenChangesShareATime(int limit) throws Exception {
        // Three deployments changed at the same time, and two at another.
        for (int number = 1; number <= 5; number++) {
            plan(jdbc, number, SHA, "succeeded", "Tobias Wasner", 1003, null, T0, T0, number <= 3 ? T1 : T2);
        }
        List<String> expected = jdbc.queryForList("SELECT id::text FROM deployment_plans ORDER BY last_activity_at, id",
            String.class);

        List<String> walked = new ArrayList<>();
        String cursor = null;
        int pages = 0;
        do {
            JsonNode page = read("?limit=" + limit + (cursor == null ? "" : "&cursor=" + cursor));
            page.get("deployments").forEach(entry -> walked.add(entry.get("id").asText()));
            cursor = page.get("next_cursor").isNull() ? null : page.get("next_cursor").asText();
            pages++;
        } while (cursor != null && pages < 20);

        assertThat(walked).containsExactlyElementsOf(expected);
        assertThat(pages).isEqualTo((5 + limit - 1) / limit);
    }

    @Test
    void sinceKeepsTheChangesFromThatTimeOn() throws Exception {
        plan(jdbc, 1, SHA, "succeeded", "Tobias Wasner", 1003, null, T0, T0, T0);
        plan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, null, T0, T0, T1);
        plan(jdbc, 3, SHA, "succeeded", "Tobias Wasner", 1003, null, T0, T0, T2);

        // The time is included, so that what changed in the same instant is not lost.
        assertThat(numbers(read("?since=" + T1))).containsExactly(2L, 3L);
        assertThat(numbers(read("?since=" + T2))).containsExactly(3L);
        assertThat(numbers(read("?since=" + T2.plusSeconds(1)))).isEmpty();
        assertThat(numbers(read(""))).containsExactly(1L, 2L, 3L);
    }

    @Test
    void aDeploymentThatChangedMovesToTheEndOfTheFeed() throws Exception {
        UUID first = plan(jdbc, 1, SHA, "running", "Tobias Wasner", 1003, null, T0, null, T0);
        plan(jdbc, 2, SHA, "succeeded", "Tobias Wasner", 1003, null, T0, T0, T1);
        assertThat(numbers(read(""))).containsExactly(1L, 2L);

        jdbc.update("UPDATE deployment_plans SET status = 'succeeded', finished_at = ?, last_activity_at = ? WHERE id = ?",
            Timestamp.from(T2), Timestamp.from(T2), first);

        // A reader that remembers T1 sees the end of the first deployment, which it read as running.
        assertThat(numbers(read(""))).containsExactly(2L, 1L);
        assertThat(numbers(read("?since=" + T2))).containsExactly(1L);
    }

    @ParameterizedTest
    @ValueSource(strings = {"limit=0", "limit=501", "limit=-1", "limit=x", "cursor=x", "cursor=1_2", "cursor=",
        "since=yesterday"})
    void invalidInputIsRefused(String query) throws Exception {
        mvc.perform(get(PATH + "?" + query).header("Authorization", "Bearer " + TOKEN))
            .andExpect(status().isBadRequest());
    }

    @Test
    void anEnvironmentWithoutATokenHasNoFeedAtAll() throws Exception {
        for (String token : new String[] {"", "too-short"}) {
            AuditPeers off = new AuditPeers(new AuditPeerProperties(token, List.of(), null));
            MockMvc standalone = MockMvcBuilders.standaloneSetup(new AuditFeedController(off, null)).build();

            // Not even a request that shows the token that was set gets an answer: the path does not exist for anyone.
            standalone.perform(get(PATH)).andExpect(status().isNotFound());
            standalone.perform(get(PATH).header("Authorization", "Bearer " + token)).andExpect(status().isNotFound());
        }
    }

    private JsonNode read(String query) throws Exception {
        String body = mvc.perform(get(PATH + query).header("Authorization", "Bearer " + TOKEN))
            .andExpect(status().isOk()).andReturn().getResponse().getContentAsString();
        return json.readTree(body);
    }

    private static List<Long> numbers(JsonNode page) {
        List<Long> numbers = new ArrayList<>();
        page.get("deployments").forEach(entry -> numbers.add(entry.get("number").asLong()));
        return numbers;
    }
}
