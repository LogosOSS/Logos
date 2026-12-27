package de.tum.cit.aet.logos.logoswebservice.identity;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.delete;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.patch;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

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
class ApiKeyAdminControllerTest {

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @MockitoBean JwtDecoder jwtDecoder;

    @Test
    void getTeamApiKeys_requiresAppAdminOrAbove() throws Exception {
        mvc.perform(get("/admin/teams/2001/api-keys")
                .with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void getTeamApiKeys_logosAdminReturnsKeys() throws Exception {
        mvc.perform(get("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray());
    }

    @Test
    void createAppKey_requiresAppAdminOrAbove() throws Exception {
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"name\":\"test-key\",\"key_type\":\"application\",\"environment\":\"test\",\"environment_type\":\"test\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void createAppKey_logosAdminCreatesKey() throws Exception {
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"new-app-key\",\"key_type\":\"application\",\"environment\":\"development\",\"environment_type\":\"development\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Application Key created"))
           .andExpect(jsonPath("$.id").isNumber())
           .andExpect(jsonPath("$.api_key").isString());
    }

    @Test
    void createAppKey_rejectsDuplicateEnvironment() throws Exception {
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"key-a\",\"key_type\":\"application\",\"environment\":\"prod\",\"environment_type\":\"production\"}"))
           .andExpect(status().isOk());
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"key-b\",\"key_type\":\"application\",\"environment\":\"prod\",\"environment_type\":\"production\"}"))
           .andExpect(status().isBadRequest());
    }

    private String createBody(String environmentJson, String typeJson) {
        return "{\"name\":\"k\",\"key_type\":\"application\"" + environmentJson + typeJson + "}";
    }

    @Test
    void createAppKey_storesAFreeTextEnvironmentAndTheCanonicalType() throws Exception {
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content(createBody(",\"environment\":\"  staging-eu \"", ",\"environment_type\":\" Dev \"")))
           .andExpect(status().isOk());
        var row = jdbc.queryForMap(
            "SELECT environment, environment_type FROM api_keys WHERE name = 'k' AND team_id = 2001");
        org.assertj.core.api.Assertions.assertThat(row.get("environment")).isEqualTo("staging-eu");
        org.assertj.core.api.Assertions.assertThat(row.get("environment_type")).isEqualTo("development");
    }

    @Test
    void createAppKey_rejectsMissingOrUnknownType() throws Exception {
        for (String type : new String[] {"", ",\"environment_type\":\"staging\""}) {
            mvc.perform(post("/admin/teams/2001/api-keys")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content(createBody(",\"environment\":\"staging-eu\"", type)))
               .andExpect(status().isBadRequest())
               .andExpect(jsonPath("$.detail")
                   .value("environment_type must be one of: production, test, development, other"));
        }
    }

    @Test
    void createAppKey_rejectsATooLongEnvironment() throws Exception {
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content(createBody(",\"environment\":\"" + "x".repeat(65) + "\"", ",\"environment_type\":\"test\"")))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.detail").value("environment must be 1 to 64 characters"));
    }

    @Test
    void createAppKey_namesAnEmptyEnvironmentAfterItsTypeAndCountsUp() throws Exception {
        String[] empty = {"", ",\"environment\":\"   \"", ",\"environment\":\"\""};
        for (String env : empty) {
            mvc.perform(post("/admin/teams/2001/api-keys")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content(createBody(env, ",\"environment_type\":\"test\"")))
               .andExpect(status().isOk());
        }
        var names = jdbc.queryForList(
            "SELECT environment FROM api_keys WHERE name = 'k' AND team_id = 2001 AND environment_type = 'test' "
                + "ORDER BY id", String.class);
        org.assertj.core.api.Assertions.assertThat(names).containsExactly("test", "test-2", "test-3");
    }

    @Test
    void createAppKey_aGivenNameIsNeverGenerated() throws Exception {
        mvc.perform(post("/admin/teams/2001/api-keys")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content(createBody(",\"environment\":\"staging-eu\"", ",\"environment_type\":\"test\"")))
           .andExpect(status().isOk());
        var row = jdbc.queryForMap("SELECT environment FROM api_keys WHERE name = 'k' AND team_id = 2001");
        org.assertj.core.api.Assertions.assertThat(row.get("environment")).isEqualTo("staging-eu");
    }

    @Test
    void patchKey_setsNameAndCanonicalTypeOnApplicationKey() throws Exception {
        mvc.perform(patch("/admin/api-keys/3002")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"environment\":\" staging-eu \",\"environment_type\":\"TEST\"}"))
           .andExpect(status().isOk());
        var row = jdbc.queryForMap("SELECT environment, environment_type FROM api_keys WHERE id = 3002");
        org.assertj.core.api.Assertions.assertThat(row.get("environment")).isEqualTo("staging-eu");
        org.assertj.core.api.Assertions.assertThat(row.get("environment_type")).isEqualTo("test");
    }

    @Test
    void patchKey_rejectsUnknownTypeOnApplicationKey() throws Exception {
        mvc.perform(patch("/admin/api-keys/3002")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"environment_type\":\"staging\"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.detail")
               .value("environment_type must be one of: production, test, development, other"));
    }

    @Test
    void patchKey_rejectsBlankEnvironmentOnApplicationKey() throws Exception {
        mvc.perform(patch("/admin/api-keys/3002")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"environment\":\"  \"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.detail").value("environment must be 1 to 64 characters"));
    }

    @Test
    void patchKey_leavesEnvironmentAndTypeOfADeveloperKeyAlone() throws Exception {
        var before = jdbc.queryForMap("SELECT environment, environment_type FROM api_keys WHERE id = 3001");
        mvc.perform(patch("/admin/api-keys/3001")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"environment\":\"\",\"environment_type\":\"bogus\"}"))
           .andExpect(status().isOk());
        org.assertj.core.api.Assertions.assertThat(jdbc.queryForMap(
            "SELECT environment, environment_type FROM api_keys WHERE id = 3001")).isEqualTo(before);
    }

    @Test
    void deactivateKey_requiresAppAdminOrAbove() throws Exception {
        mvc.perform(delete("/admin/api-keys/3001")
                .with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void deactivateKey_logosAdminDeactivatesApplicationKey() throws Exception {
        mvc.perform(delete("/admin/api-keys/3002")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("API Key deleted successfully"));
    }

    @Test
    void deactivateKey_rejectsDeveloperKeys() throws Exception {
        mvc.perform(delete("/admin/api-keys/3001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isConflict());
    }

    @Test
    void patchKey_logosAdminUpdatesKey() throws Exception {
        mvc.perform(patch("/admin/api-keys/3001")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"log\":\"FULL\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("API Key updated successfully"));
    }

    @Test
    void patchKey_returnsNotFoundForMissingKey() throws Exception {
        mvc.perform(patch("/admin/api-keys/99999")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"log\":\"FULL\"}"))
           .andExpect(status().isNotFound());
    }

    @Test
    void getTeamApiKeys_hidesOtherMembersPersonalKeys() throws Exception {
        // adminuser (1002) owns team 2001: sees its own developer key, not those of testuser or logosadmin.
        mvc.perform(get("/admin/teams/2001/api-keys")
                .with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[?(@.id == 3003)].key_value").value("admin-key-1"))
           .andExpect(jsonPath("$[?(@.id == 3001)].key_value").value(org.hamcrest.Matchers.contains((Object) null)))
           .andExpect(jsonPath("$[?(@.id == 3004)].key_value").value(org.hamcrest.Matchers.contains((Object) null)));
    }

    @Test
    void rotateKey_ofAnotherMembersPersonalKeyDoesNotReturnTheNewValue() throws Exception {
        mvc.perform(post("/admin/api-keys/3004/rotate")
                .with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("API key rotated successfully"))
           .andExpect(jsonPath("$.api_key").doesNotExist());
    }

    @Test
    void rotateKey_ofOwnPersonalKeyReturnsTheNewValue() throws Exception {
        mvc.perform(post("/admin/api-keys/3003/rotate")
                .with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.api_key").isString());
    }
}
