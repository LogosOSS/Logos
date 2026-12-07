package de.tum.cit.aet.logos.logoswebservice.deployments;

import static org.hamcrest.Matchers.containsString;
import static org.hamcrest.Matchers.nullValue;
import static org.mockito.Mockito.when;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.UUID;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.core.io.ClassPathResource;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.ResultActions;
import org.springframework.test.web.servlet.request.RequestPostProcessor;

import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.GitHubBuildSource;

/**
 * A Logos that nobody configured is protected (Prod): its page asks for a confirmation, it accepts only builds of main
 * and release versions, and it refuses a build that lacks a database change. The test does not set
 * {@code logos.deployments.protect}, so it also pins that default. Only Logos admins deploy here. Dev and Test switch
 * the protection off. GitHub and the registry are stand-ins.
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
})
@Sql(scripts = "/sql/seed-identity.sql", executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(statements = {
    "DELETE FROM deployment_steps",
    "DELETE FROM deployment_plans",
    "DELETE FROM deployers",
}, executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
@Sql(scripts = "/sql/cleanup-identity.sql", executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class DeploymentProtectionTest {

    @Autowired MockMvc mvc;
    @Autowired ObjectMapper json;
    @MockitoBean JwtDecoder jwtDecoder;
    @MockitoBean GitHubBuildSource github;

    private ResultActions rawStart(String tag) throws Exception {
        return mvc.perform(post("/deployments/plans")
            .with(TestJwt.logosAdmin())
            .contentType("application/json")
            .content(json.writeValueAsString(Map.of("tag", tag))));
    }

    private ResultActions rawCheck(String tag) throws Exception {
        return mvc.perform(get("/deployments/check").param("tag", tag).with(TestJwt.logosAdmin()));
    }

    /** A core deployer that was seen just now, so that nothing but the protection can refuse a start. */
    private void onlineCoreDeployer() throws Exception {
        String key = json.readTree(mvc.perform(post("/deployments/deployers")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"prod-core\",\"kind\":\"core\"}"))
            .andExpect(status().isCreated())
            .andReturn().getResponse().getContentAsString()).get("key").asText();
        mvc.perform(post("/deployments/deployer/poll")
                .header("Authorization", "Bearer " + key)
                .contentType("application/json")
                .content("{\"wait_s\":0,\"kind\":\"core\",\"version\":\"0.1.0\"}"))
            .andExpect(status().isOk());
    }

    @Test
    void onlyLogosAdminsDeployOnAProtectedLogos() throws Exception {
        for (RequestPostProcessor user : List.of(TestJwt.testUser(), TestJwt.adminUser())) {
            mvc.perform(get("/deployments/overview").with(user)).andExpect(status().isForbidden());
            mvc.perform(get("/deployments/plans").with(user)).andExpect(status().isForbidden());
            mvc.perform(get("/deployments/builds").with(user)).andExpect(status().isForbidden());
            mvc.perform(get("/deployments/check").param("tag", "1.0.2").with(user)).andExpect(status().isForbidden());
            mvc.perform(post("/deployments/plans")
                    .with(user)
                    .contentType("application/json")
                    .content("{\"tag\":\"1.0.2\"}"))
                .andExpect(status().isForbidden());
            mvc.perform(post("/deployments/plans/" + UUID.randomUUID() + "/abandon").with(user))
                .andExpect(status().isForbidden());
            mvc.perform(get("/me").with(user)).andExpect(jsonPath("$.can_deploy").value(false));
        }
        mvc.perform(get("/me").with(TestJwt.logosAdmin())).andExpect(jsonPath("$.can_deploy").value(true));
    }

    @Test
    void theOverviewTellsThePageThatItHasToAskForAConfirmation() throws Exception {
        mvc.perform(get("/deployments/overview").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.requires_confirmation").value(true));
    }

    @Test
    void aProtectedLogosAcceptsOnlyBuildsOfMainAndReleaseVersions() throws Exception {
        onlineCoreDeployer();

        rawStart("latest")
            .andExpect(status().isBadRequest())
            .andExpect(jsonPath("$.error").value("This Logos accepts only builds of main (the full commit hash) and "
                + "release versions like '1.0.2', not 'latest'."));
        rawStart("pr-93").andExpect(status().isBadRequest());
        rawCheck("pr-93").andExpect(status().isBadRequest());
        rawStart("1.0.2").andExpect(status().isCreated());
    }

    @Test
    void aProtectedLogosRefusesABuildThatLacksADatabaseChange() throws Exception {
        onlineCoreDeployer();
        // The build lacks the last change of this version.
        String changelog = new ClassPathResource("liquibase/changelog/master.xml")
            .getContentAsString(StandardCharsets.UTF_8);
        int last = changelog.lastIndexOf("<include ");
        String older = changelog.substring(0, last) + changelog.substring(changelog.indexOf("/>", last) + 2);
        String sha = "a".repeat(40);
        when(github.file(sha, "logos-webservice/src/main/resources/liquibase/changelog/master.xml"))
            .thenReturn(Optional.of(older));

        rawCheck(sha)
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.tag").value(sha))
            .andExpect(jsonPath("$.refusal").value(containsString("lacks database changes")));
        rawStart(sha)
            .andExpect(status().isConflict())
            .andExpect(jsonPath("$.detail").value(containsString("lacks database changes")));
        mvc.perform(get("/deployments/plans").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$").isEmpty());
    }

    @Test
    void aBuildThatCannotBeComparedStartsWithAWarning() throws Exception {
        onlineCoreDeployer();

        rawCheck("1.0.3")
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.refusal").value(nullValue()))
            .andExpect(jsonPath("$.warnings[0]").value(containsString("could not compare this build")));
        rawStart("1.0.3").andExpect(status().isCreated());
    }
}
