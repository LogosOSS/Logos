package de.tum.cit.aet.logos.logoswebservice.configuration;

import static org.assertj.core.api.Assertions.assertThat;

import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import javax.sql.DataSource;
import org.junit.jupiter.api.Test;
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
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.TransactionStatus;
import org.springframework.transaction.support.DefaultTransactionDefinition;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ApiKeyProviderPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamProviderPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.PermissionService;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.delete;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put;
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
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-configuration.sql", "/sql/seed-admin.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-admin.sql", "/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class PermissionControllerTest {

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired DataSource dataSource;
    @Autowired PlatformTransactionManager txManager;
    @Autowired TeamProviderPermissionRepository teamProviderRepo;
    @Autowired ApiKeyProviderPermissionRepository apiKeyProviderRepo;
    @MockitoBean JwtDecoder jwtDecoder;

    @Test
    void customKeysFollowOnlyTheirSelectedCloudSyncAndKeepManualGrants() throws Exception {
        jdbc.update("UPDATE api_keys SET team_id = 2001, use_custom_permissions = true WHERE id IN (3001, 3002)");
        jdbc.update("""
            INSERT INTO providers (id, name, base_url, provider_type, privacy_level, auth_name, auth_format)
            VALUES (6002, 'second-cloud', 'https://second.invalid', 'cloud', 'LOCAL', '', '')
            """);
        jdbc.update("INSERT INTO model_provider (provider_id, model_id) VALUES (6002,5001), (6001,5002)");
        String path = "/admin/api-keys/3002/custom-permissions";
        String request = """
            {"provider_ids":[6001,6002],"model_ids":[5002],"all_local_providers":false,"all_synced_model_provider_ids":[6001]}
            """;
        mvc.perform(put(path).with(TestJwt.adminUser()).contentType("application/json").content(request))
            .andExpect(status().isNoContent());
        mvc.perform(get(path).with(TestJwt.adminUser())).andExpect(status().isOk())
            .andExpect(jsonPath("$.all_local_providers").value(false))
            .andExpect(jsonPath("$.all_synced_model_provider_ids[0]").value(6001))
            .andExpect(jsonPath("$.model_ids[0]").value(5002));
        String query = "SELECT provider_id FROM allowed_key_model_deployments WHERE model_id = 5001 AND api_key_id IN (3001,3002)";
        assertThat(jdbc.queryForList(query, Integer.class)).isEmpty();
        jdbc.update("""
            UPDATE model_provider mp SET cloud_synced_provider_url = p.base_url, cloud_synced_model_name = m.name
            FROM providers p, models m WHERE p.id = mp.provider_id AND m.id = mp.model_id AND mp.model_id = 5001
            """);
        assertThat(jdbc.queryForList(query, Integer.class)).containsExactly(6001);
        jdbc.update("UPDATE api_keys SET use_custom_permissions = false WHERE id = 3002");
        assertThat(jdbc.queryForList(query, Integer.class)).isEmpty();
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3002");
        mvc.perform(put(path).with(TestJwt.adminUser()).contentType("application/json").content(request.replace("[6001]", "[]")))
            .andExpect(status().isNoContent());
        assertThat(jdbc.queryForList(query, Integer.class)).isEmpty();
        assertThat(jdbc.queryForList("SELECT model_id FROM allowed_key_model_deployments WHERE api_key_id = 3002", Integer.class))
            .containsExactly(5002);
    }

    @Test
    void developerKeyFollowsNewSharedLocalWorkersWithoutAddingModelsOrExplicitGrants() throws Exception {
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        String path = "/admin/api-keys/3001/custom-permissions";
        String request = """
            {"provider_ids":[],"model_ids":[5001],"all_local_providers":true,"all_synced_model_provider_ids":[]}
            """;
        mvc.perform(put(path).with(TestJwt.adminUser()).contentType("application/json").content(request))
            .andExpect(status().isNoContent());
        jdbc.update("""
            INSERT INTO providers (id, name, base_url, provider_type, privacy_level, reserved, auth_name, auth_format)
            VALUES (6002, 'shared', '', 'logosnode', 'LOCAL', false, '', ''),
                   (6003, 'reserved', '', 'logosnode', 'LOCAL', true, '', ''),
                   (6004, 'external', '', 'logosnode', 'THIRD_PARTY_HARDWARE', false, '', '')
            """);
        jdbc.update("INSERT INTO model_provider (provider_id,model_id) VALUES (6002,5001),(6002,5002),(6003,5001),(6004,5001)");
        mvc.perform(get(path).with(TestJwt.adminUser())).andExpect(status().isOk())
            .andExpect(jsonPath("$.all_local_providers").value(true)).andExpect(jsonPath("$.provider_ids").isEmpty());
        String query = "SELECT provider_id FROM allowed_key_model_deployments WHERE api_key_id = 3001";
        assertThat(jdbc.queryForList(query, Integer.class)).containsExactly(6002);
        mvc.perform(put(path).with(TestJwt.adminUser()).contentType("application/json").content(request.replace("[]", "[6002]")))
            .andExpect(status().isBadRequest());
        mvc.perform(put(path).with(TestJwt.forSeededUser(1006, "kcmember", "chair-member"))
                .contentType("application/json").content(request)).andExpect(status().isForbidden());
        jdbc.update("UPDATE providers SET reserved = true WHERE id = 6002");
        assertThat(jdbc.queryForList(query, Integer.class)).isEmpty();
        jdbc.update("UPDATE providers SET reserved = false WHERE id = 6002");
        mvc.perform(put(path).with(TestJwt.adminUser()).contentType("application/json").content(request.replace("true", "false")))
            .andExpect(status().isNoContent());
        assertThat(jdbc.queryForList(query, Integer.class)).isEmpty();
        assertThat(jdbc.queryForList("SELECT model_id FROM api_key_model_permissions WHERE api_key_id = 3001", Integer.class))
            .containsExactly(5001);
    }

    @Test
    void cloudAutoAccessIsAdminOnlyAndRequiresAnEligibleGrantedCloudProvider() throws Exception {
        String list = "/admin/teams/2001/cloud-model-auto-access";
        String preference = list + "/6001";
        mvc.perform(get(list).with(TestJwt.adminUser())).andExpect(status().isForbidden());
        mvc.perform(put(preference).with(TestJwt.adminUser())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isForbidden());
        mvc.perform(put(preference).with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
            .andExpect(status().isBadRequest());
        jdbc.update("DELETE FROM team_provider_permissions WHERE team_id = 2001 AND provider_id = 6001");
        mvc.perform(put(preference).with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isNotFound());

        mvc.perform(post("/admin/teams/2001/provider-permissions/6001").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk());
        jdbc.update("""
            INSERT INTO providers (id, name, provider_type, privacy_level, auth_name, auth_format)
            VALUES (6002, 'Local worker', 'logosnode', 'LOCAL', 'Authorization', 'Bearer {}')
            """);
        mvc.perform(post("/admin/teams/2001/provider-permissions/6002").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk());
        mvc.perform(put(list + "/6002").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isBadRequest());
        mvc.perform(get(list).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(0));
        mvc.perform(put(preference).with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isNoContent());
        mvc.perform(get(list).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$[0]").value(6001));
        mvc.perform(put(preference).with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":false}"))
            .andExpect(status().isNoContent());
        mvc.perform(get(list).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(0));
        mvc.perform(put(preference).with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isNoContent());
        mvc.perform(delete("/admin/teams/2001/provider-permissions/6001").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk());
        mvc.perform(post("/admin/teams/2001/provider-permissions/6001").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk());
        mvc.perform(get(list).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void autoAllowedModelsListOnlyConfirmedDeploymentsOfOptedInProviders() throws Exception {
        String list = "/admin/teams/2001/auto-allowed-models";
        String sync = """
            UPDATE model_provider mp SET cloud_synced_provider_url = p.base_url, cloud_synced_model_name = m.name
            FROM providers p, models m WHERE p.id = mp.provider_id AND m.id = mp.model_id AND mp.model_id = ?
            """;
        jdbc.update("INSERT INTO model_provider (provider_id, model_id) VALUES (6001, 5002)");
        jdbc.update(sync, 5001);
        mvc.perform(get(list).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(0));

        mvc.perform(post("/admin/teams/2001/provider-permissions/6001").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk());
        mvc.perform(put("/admin/teams/2001/cloud-model-auto-access/6001").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isNoContent());
        // The unconfirmed deployment of the second model stays out of the list.
        mvc.perform(get(list).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].model_id").value(5001))
            .andExpect(jsonPath("$[0].model_name").value("gpt-4"))
            .andExpect(jsonPath("$[0].provider_id").value(6001))
            .andExpect(jsonPath("$[0].provider_name").value("openai-provider"));
        jdbc.update(sync, 5002);
        mvc.perform(get(list).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(2))
            .andExpect(jsonPath("$[0].model_name").value("gpt-3.5"));

        mvc.perform(get(list).with(TestJwt.forSeededUser(1006, "kcmember", "chair-member")))
            .andExpect(status().isForbidden());
        mvc.perform(get(list).with(TestJwt.testUser())).andExpect(status().isForbidden());

        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        mvc.perform(get(list).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void editingVisiblePermissionsPreservesStoredGrantsOutsideTeamPrivacy() throws Exception {
        jdbc.update("""
            INSERT INTO providers (id, name, provider_type, privacy_level, auth_name, auth_format)
            VALUES (6002, 'local', 'logosnode', 'LOCAL', 'Authorization', 'Bearer {}')
            """);
        jdbc.update("INSERT INTO model_provider (id, provider_id, model_id) VALUES (7002, 6002, 5002)");
        var targets = java.util.List.of("/admin/teams/2001", "/admin/api-keys/3001");
        for (String target : targets) {
            mvc.perform(put(target + "/provider-permissions").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"provider_ids\":[6001,6002]}"))
                .andExpect(status().isOk());
            mvc.perform(put(target + "/model-permissions").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"model_ids\":[5001,5002]}"))
                .andExpect(status().isOk());
        }
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        mvc.perform(delete("/admin/teams/2001/provider-permissions/6002").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk());
        for (String target : targets) {
            mvc.perform(put(target + "/model-permissions").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"model_ids\":[]}"))
                .andExpect(status().isOk());
            mvc.perform(put(target + "/provider-permissions").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"provider_ids\":[]}"))
                .andExpect(status().isOk());
            mvc.perform(get(target + "/model-permissions").with(TestJwt.logosAdmin()))
                .andExpect(status().isOk()).andExpect(jsonPath("$").isEmpty());
        }
        jdbc.update("UPDATE teams SET privacy_scope = 'WORLDWIDE' WHERE id = 2001");
        for (String target : targets) {
            mvc.perform(get(target + "/provider-permissions").with(TestJwt.logosAdmin()))
                .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
                .andExpect(jsonPath("$[0]").value(6001));
            mvc.perform(get(target + "/model-permissions").with(TestJwt.logosAdmin()))
                .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
                .andExpect(jsonPath("$[0]").value(5001));
        }
    }

    @Test
    void localTeamCannotGrantOrDiscoverACloudDeploymentEvenWithLocalProviderLabel() throws Exception {
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        for (String target : java.util.List.of("/admin/teams/2001", "/admin/api-keys/3001")) {
            mvc.perform(get(target + "/permission-catalog").with(TestJwt.adminUser()))
                .andExpect(status().isOk()).andExpect(jsonPath("$[?(@.id == 6001)]").isEmpty());
            mvc.perform(put(target + "/provider-permissions").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"provider_ids\":[6001]}"))
                .andExpect(status().isForbidden());
            mvc.perform(put(target + "/model-permissions").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"model_ids\":[5001]}"))
                .andExpect(status().isForbidden());
        }
        mvc.perform(post("/logosdb/get_model").with(TestJwt.adminUser())
                .contentType("application/json").content("{\"id\":5001}")).andExpect(status().isNotFound());
    }

    @Test
    void getApiKeyModelPermissions_emptyByDefault() throws Exception {
        mvc.perform(get("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void setAndGetApiKeyModelPermissions() throws Exception {
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("API Key model permissions updated"));

        mvc.perform(get("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0]").value(5001));
    }

    @Test
    void setApiKeyModelPermissions_requiresAppAdminOrAbove() throws Exception {
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void getApiKeyProviderPermissions_emptyByDefault() throws Exception {
        mvc.perform(get("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void setApiKeyProviderPermissions_prunesModels() throws Exception {
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());

        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":[]}"))
           .andExpect(status().isOk());

        mvc.perform(get("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void appAdminTeamOwnerCanOverrideApiKeyPermissions() throws Exception {
        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isOk());

        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());

        mvc.perform(get("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0]").value(6001));

        mvc.perform(get("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[0]").value(5001));
    }

    @Test
    void appAdminCannotOverrideKeyOutsideOwnedTeam() throws Exception {
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.forSeededUser(1006, "kcmember", "chair-member"))
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void appAdminTeamOwnerCanGrantApiKeyPermissionsBeyondTheTeamPermissions() throws Exception {
        // Team 2001 has no team-level permissions at all.
        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isOk());

        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());

        assertTrue(jdbc.queryForObject(
            "SELECT EXISTS (SELECT 1 FROM api_key_provider_permissions WHERE api_key_id = 3001 AND provider_id = 6001)",
            Boolean.class));
        assertTrue(jdbc.queryForObject(
            "SELECT EXISTS (SELECT 1 FROM api_key_model_permissions WHERE api_key_id = 3001 AND model_id = 5001)",
            Boolean.class));
    }

    @Test
    void teamOwnerGetsTheFullPermissionCatalogWithoutCredentials() throws Exception {
        // Team 2001 has no team permissions, and the owner has no provider
        // access of their own; the catalog still lists every provider.
        mvc.perform(get("/admin/api-keys/3001/permission-catalog")
                .with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[?(@.id == 6001)].name").value("openai-provider"))
           .andExpect(jsonPath("$[?(@.id == 6001)].models[0].model_id").value(5001))
           .andExpect(jsonPath("$[?(@.id == 6001)].models[0].model_name").value("gpt-4"))
           .andExpect(jsonPath("$[*].base_url").doesNotExist())
           .andExpect(jsonPath("$[*].api_key").doesNotExist())
           .andExpect(jsonPath("$[*].auth_name").doesNotExist())
           .andExpect(jsonPath("$[*].auth_format").doesNotExist())
           .andExpect(jsonPath("$[*].models[*].endpoint").doesNotExist())
           .andExpect(jsonPath("$[*].models[*].api_key").doesNotExist());
    }

    @Test
    void appAdminCannotReadThePermissionCatalogOfAKeyOutsideOwnedTeam() throws Exception {
        mvc.perform(get("/admin/api-keys/3001/permission-catalog")
                .with(TestJwt.forSeededUser(1006, "kcmember", "chair-member")))
           .andExpect(status().isForbidden());
    }

    @Test
    void removingAProviderFromAnApiKeyRemovesThatKeysModelsOfTheProvider() throws Exception {
        jdbc.update("INSERT INTO api_key_provider_permissions (api_key_id, provider_id) VALUES (3001, 6001)");
        jdbc.update("INSERT INTO api_key_model_permissions (api_key_id, model_id) VALUES (3001, 5001)");

        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_ids\":[]}"))
           .andExpect(status().isOk());

        assertFalse(jdbc.queryForObject(
            "SELECT EXISTS (SELECT 1 FROM api_key_model_permissions WHERE api_key_id = 3001)",
            Boolean.class));
    }

    @Test
    void getTeamModelPermissions_emptyByDefault() throws Exception {
        mvc.perform(get("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void appAdminCannotReadPermissionsForATeamTheyDoNotOwn() throws Exception {
        mvc.perform(get("/admin/teams/2001/model-permissions")
                .with(TestJwt.forSeededUser(1006, "kcmember", "chair-member")))
           .andExpect(status().isForbidden());

        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.forSeededUser(1006, "kcmember", "chair-member")))
           .andExpect(status().isForbidden());
    }

    @Test
    void setTeamModelPermissions_logosAdminCanSet() throws Exception {
        mvc.perform(put("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001,5002]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Team model permissions updated"));

        mvc.perform(get("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(2));
    }

    @Test
    void setTeamProviderPermissions_requiresLogosAdmin() throws Exception {
        mvc.perform(put("/admin/teams/2001/provider-permissions")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void setTeamProviderPermissions_logosAdminCanSet() throws Exception {
        mvc.perform(put("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Team provider permissions updated"));
    }

    @Test
    void getTeamProviderPermissions_emptyByDefault() throws Exception {
        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void addTeamProviderPermission_requiresLogosAdmin() throws Exception {
        mvc.perform(post("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.adminUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void addTeamProviderPermission_addsOnlyThisGrant() throws Exception {
        // A second provider so "the other grants are kept" is observable.
        jdbc.update("INSERT INTO providers (id, name, base_url, provider_type, privacy_level, auth_name, auth_format) "
            + "VALUES (6002, 'second-provider', 'https://api.second.example', 'cloud', 'LOCAL', 'Authorization', 'Bearer {}')");

        mvc.perform(put("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());

        mvc.perform(post("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Team provider permission added"));
        mvc.perform(post("/admin/teams/2001/provider-permissions/6002")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());

        // Each add appends one grant without replacing the team's other grants...
        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(2))
           .andExpect(jsonPath("$[0]").value(6001))
           .andExpect(jsonPath("$[1]").value(6002));

        // ...re-adding the same grant is idempotent (no duplicate rows)...
        mvc.perform(post("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(2));

        // ...and the add path never re-runs the model-grant cascade.
        mvc.perform(get("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1))
           .andExpect(jsonPath("$[0]").value(5001));
    }

    @Test
    void removeTeamProviderPermission_requiresLogosAdmin() throws Exception {
        mvc.perform(delete("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.adminUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void removeTeamProviderPermission_removesOnlyThisGrant() throws Exception {
        // A second provider so "the other grants are kept" is observable.
        jdbc.update("INSERT INTO providers (id, name, base_url, provider_type, privacy_level, auth_name, auth_format) "
            + "VALUES (6002, 'second-provider', 'https://api.second.example', 'cloud', 'LOCAL', 'Authorization', 'Bearer {}')");

        mvc.perform(put("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());
        mvc.perform(post("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
        mvc.perform(post("/admin/teams/2001/provider-permissions/6002")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());

        // Removes exactly the requested grant, keeping the team's other grants...
        mvc.perform(delete("/admin/teams/2001/provider-permissions/6002")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.result").value("Team provider permission removed"));
        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1))
           .andExpect(jsonPath("$[0]").value(6001));

        // ...removing a missing grant is an idempotent no-op...
        mvc.perform(delete("/admin/teams/2001/provider-permissions/6002")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1));

        // ...and the model grant stays: 5001 is still reachable via 6001.
        mvc.perform(get("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1))
           .andExpect(jsonPath("$[0]").value(5001));
    }

    @Test
    void removeTeamProviderPermission_prunesOrphanedModelGrants() throws Exception {
        // Provider 6002 hosts model 5002, so revoking 6001 orphans only 5001.
        jdbc.update("INSERT INTO providers (id, name, base_url, provider_type, privacy_level, auth_name, auth_format) "
            + "VALUES (6002, 'second-provider', 'https://api.second.example', 'cloud', 'LOCAL', 'Authorization', 'Bearer {}')");
        jdbc.update("INSERT INTO model_provider (id, provider_id, model_id, endpoint, api_key) "
            + "VALUES (7002, 6002, 5002, NULL, NULL)");

        mvc.perform(put("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001,5002]}"))
           .andExpect(status().isOk());
        mvc.perform(post("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
        mvc.perform(post("/admin/teams/2001/provider-permissions/6002")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());

        // Revoking the only host of 5001 prunes that model grant in the same
        // transaction, while 5002 — still reachable via 6002 — is preserved.
        mvc.perform(delete("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
        mvc.perform(get("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1))
           .andExpect(jsonPath("$[0]").value(6002));
        mvc.perform(get("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(1))
           .andExpect(jsonPath("$[0]").value(5002));
    }

    @Test
    void reducingTeamPermissionsKeepsCustomApiKeyPermissions() throws Exception {
        jdbc.update("INSERT INTO team_provider_permissions (team_id, provider_id) VALUES (2001, 6001)");
        jdbc.update("INSERT INTO team_model_permissions (team_id, model_id) VALUES (2001, 5001)");
        jdbc.update("INSERT INTO api_key_provider_permissions (api_key_id, provider_id) VALUES (3001, 6001)");
        jdbc.update("INSERT INTO api_key_model_permissions (api_key_id, model_id) VALUES (3001, 5001)");

        mvc.perform(put("/admin/teams/2001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[]}"))
           .andExpect(status().isOk());

        mvc.perform(delete("/admin/teams/2001/provider-permissions/6001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());

        mvc.perform(put("/admin/teams/2001/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":[]}"))
           .andExpect(status().isOk());

        assertTrue(jdbc.queryForObject(
            "SELECT EXISTS (SELECT 1 FROM api_key_provider_permissions WHERE api_key_id = 3001 AND provider_id = 6001)",
            Boolean.class));
        assertTrue(jdbc.queryForObject(
            "SELECT EXISTS (SELECT 1 FROM api_key_model_permissions WHERE api_key_id = 3001 AND model_id = 5001)",
            Boolean.class));
    }

    @Test
    void apiKeyPermissionMutations_areSerializedPerKey() throws Exception {
        DefaultTransactionDefinition def = new DefaultTransactionDefinition();
        TransactionStatus status = txManager.getTransaction(def);
        try {
            apiKeyProviderRepo.lockApiKeyPermissions(PermissionService.apiKeyPermsLockKey(3001));

            assertFalse(tryLockOnFreshConnection(PermissionService.apiKeyPermsLockKey(3001)));
            assertTrue(tryLockOnFreshConnection(PermissionService.apiKeyPermsLockKey(3002)));
            assertTrue(tryLockOnFreshConnection(PermissionService.teamProviderPermsLockKey(3001)));
        } finally {
            txManager.rollback(status);
        }
    }

    /**
     * Pins the advisory-lock contract behind the concurrent revoke/grant fix:
     * every team provider-permission mutation (full-set PUT, atomic add,
     * atomic remove) takes the same per-team, transaction-scoped lock first,
     * so a concurrent mutation cannot commit between another mutation's
     * targeted row write and its model-grant cascade under READ COMMITTED.
     */
    @Test
    void teamProviderPermissionMutations_areSerializedPerTeam() throws Exception {
        DefaultTransactionDefinition def = new DefaultTransactionDefinition();
        TransactionStatus status = txManager.getTransaction(def);
        try {
            // The very lock the add/remove/PUT paths acquire first.
            teamProviderRepo.lockTeamProviderPermissions(PermissionService.teamProviderPermsLockKey(2001));

            // A concurrent mutation of team 2001 would block on the held lock...
            assertFalse(tryLockOnFreshConnection(PermissionService.teamProviderPermsLockKey(2001)));
            // ...while another team's mutation namespace is untouched.
            assertTrue(tryLockOnFreshConnection(PermissionService.teamProviderPermsLockKey(2002)));
        } finally {
            txManager.rollback(status);
        }
    }

    /**
     * pg_try_advisory_xact_lock on a physically fresh (autocommit) connection:
     * true iff the key is currently free.
     */
    private boolean tryLockOnFreshConnection(long key) throws Exception {
        try (Connection conn = dataSource.getConnection();
             PreparedStatement ps = conn.prepareStatement("SELECT pg_try_advisory_xact_lock(" + key + ")");
             ResultSet rs = ps.executeQuery()) {
            assertTrue(rs.next());
            return rs.getBoolean(1);
        }
    }
}
