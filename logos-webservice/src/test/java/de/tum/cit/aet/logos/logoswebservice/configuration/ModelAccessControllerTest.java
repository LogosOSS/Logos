package de.tum.cit.aet.logos.logoswebservice.configuration;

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
import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.gateway.GatewayDeployment;
import de.tum.cit.aet.logos.logoswebservice.gateway.GatewayDeploymentRepository;

/**
 * Seed layout: model 5001 'gpt-4' is hosted by provider 6001
 * 'openai-provider' (model_provider 7001); model 5002 'gpt-3.5' has no
 * hosting provider. Teams 2001 'test-team' and 2002 'kc-team' exist; keys
 * 3001-3004 belong to team 2001 with use_custom_permissions = false.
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
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-configuration.sql", "/sql/seed-admin.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-admin.sql", "/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class ModelAccessControllerTest {

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @MockitoBean JwtDecoder jwtDecoder;

    private void grantTeamModel(int teamId, String modelIds) throws Exception {
        mvc.perform(put("/admin/teams/" + teamId + "/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":" + modelIds + "}"))
           .andExpect(status().isOk());
    }

    private void grantTeamProvider(int teamId, String providerIds) throws Exception {
        mvc.perform(put("/admin/teams/" + teamId + "/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":" + providerIds + "}"))
           .andExpect(status().isOk());
    }

    @Test
    void getModelAccess_requiresLogosAdmin() throws Exception {
        mvc.perform(get("/admin/models/5001/access").with(TestJwt.adminUser()))
           .andExpect(status().isForbidden());

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
    }

    @ParameterizedTest
    @ValueSource(strings = {"azure", "anthropic", "openai"})
    void teamAndKeyOptInsApplyIndependentlyToTheExactDeployment(String cloudType) throws Exception {
        jdbc.update("UPDATE teams SET privacy_scope = 'EU' WHERE id = 2001");
        jdbc.update("""
            UPDATE providers SET cloud_provider_type = ?::cloud_provider_type_enum,
                privacy_level = 'CLOUD_IN_EU_BY_US_PROVIDER', eu_processing_verified = true WHERE id = 6001
            """, cloudType);
        if (cloudType.equals("azure")) {
            jdbc.update("""
                UPDATE model_provider SET endpoint = 'example-deployment', azure_synced_endpoint = 'example-deployment',
                    azure_synced_provider_url = (SELECT base_url FROM providers WHERE id = 6001) WHERE id = 7001
                """);
        } else {
            jdbc.update("""
                UPDATE model_provider SET cloud_synced_provider_url = (SELECT base_url FROM providers WHERE id = 6001),
                    cloud_synced_model_name = (SELECT name FROM models WHERE id = 5001) WHERE id = 7001
                """);
        }
        jdbc.update("""
            INSERT INTO providers (id, name, provider_type, privacy_level, auth_name, auth_format)
            VALUES (6002, 'local-host', 'logosnode', 'LOCAL', 'Authorization', 'Bearer {}')
            """);
        jdbc.update("INSERT INTO model_provider (provider_id, model_id) VALUES (6002, 5001)");
        grantTeamProvider(2001, "[6001,6002]");
        String path = cloudType.equals("azure") ? "azure-model-auto-access" : "cloud-model-auto-access";
        setGrant("/admin/teams/2001/" + path + "/6001", true);

        String matrix = "/admin/models/5001/access";
        String team = "$.teams[?(@.team_id==2001)]";
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath(team + ".model_grant").value(false))
            .andExpect(jsonPath(team + ".effective_access").value(true))
            .andExpect(jsonPath(team + ".automatic_provider_ids[0]").value(6001));
        mvc.perform(get("/admin/teams/2001/model-permissions").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$").isEmpty());

        String key = "/admin/api-keys/3001/effective-model-deployments";
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].model_id").value(5001))
            .andExpect(jsonPath("$[0].provider_id").value(6001))
            .andExpect(jsonPath("$[0].provider_type").value("cloud"))
            .andExpect(jsonPath("$[0].base_url").doesNotExist())
            .andExpect(jsonPath("$[0].api_key").doesNotExist());
        mvc.perform(get(key).with(TestJwt.testUser())).andExpect(status().isForbidden());
        mvc.perform(get("/admin/api-keys/3002/effective-model-deployments").with(TestJwt.adminUser()))
            .andExpect(status().isForbidden());

        // The manual grant is still editable and applies to both allowed hosts.
        // With an explicit grant the matrix no longer needs an automatic-only badge.
        grantTeamModel(2001, "[5001]");
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath(team + ".model_grant").value(true))
            .andExpect(jsonPath(team + ".automatic_provider_ids[0]").doesNotExist());
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(2));
        grantTeamModel(2001, "[]");
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].provider_id").value(6001));

        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$").isEmpty());
        String custom = "/admin/api-keys/3001/custom-permissions";
        String request = """
            {"provider_ids":[6001],"model_ids":[],"all_local_providers":true,"all_synced_model_provider_ids":[6001]}
            """;
        mvc.perform(put(custom).with(TestJwt.adminUser()).contentType("application/json").content(request))
            .andExpect(status().isNoContent());
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].provider_id").value(6001));
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.api_keys[0].model_grant").value(false))
            .andExpect(jsonPath("$.api_keys[0].effective_access").value(true))
            .andExpect(jsonPath("$.api_keys[0].automatic_provider_ids[0]").value(6001))
            .andExpect(jsonPath("$.api_keys[0].provider_grants[?(@.provider_id==6002)].inherited_local").value(true));
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$").isEmpty());
        mvc.perform(put(custom).with(TestJwt.adminUser()).contentType("application/json").content(request))
            .andExpect(status().isForbidden());
        mvc.perform(put(custom).with(TestJwt.adminUser()).contentType("application/json")
                .content(request.replace("[6001]", "[]"))).andExpect(status().isNoContent());
        jdbc.update("UPDATE teams SET privacy_scope = 'EU' WHERE id = 2001");
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$[0].provider_id").value(6001));
        mvc.perform(put(custom).with(TestJwt.adminUser()).contentType("application/json")
                .content(request.replace("[6001]", "[]").replace("true", "false"))).andExpect(status().isNoContent());
        jdbc.update("INSERT INTO api_key_model_permissions (api_key_id, model_id) VALUES (3001, 5001)");
        jdbc.update("INSERT INTO api_key_provider_permissions (api_key_id, provider_id) VALUES (3001, 6002)");
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].provider_id").value(6002));
        jdbc.update("UPDATE api_keys SET is_active = false WHERE id = 3001");
        mvc.perform(get(key).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$").isEmpty());

        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath(team + ".effective_access").value(false));
    }

    @Test
    void cloudAccessRequiresTheCurrentSyncedRouteAndLeavesManualGrantsAlone() throws Exception {
        grantTeamProvider(2001, "[6001]");
        String optIn = "/admin/teams/2001/cloud-model-auto-access/6001";
        setGrant(optIn, true);
        var gateway = new GatewayDeploymentRepository(new NamedParameterJdbcTemplate(jdbc));
        String model = jdbc.queryForObject("SELECT name FROM models WHERE id = 5001", String.class);

        // A cloud link with no endpoint can also be a manual connection.
        assertThat(gateway.findPermittedDeploymentsForModel(3001, model)).isEmpty();
        jdbc.update("""
            UPDATE model_provider SET cloud_synced_provider_url = (SELECT base_url FROM providers WHERE id = 6001),
                cloud_synced_model_name = ? WHERE id = 7001
            """, model);
        assertThat(gateway.findPermittedDeploymentsForModel(3001, model))
            .extracting(GatewayDeployment::providerId).containsExactly(6001);

        jdbc.update("UPDATE model_provider SET endpoint = 'https://override.example' WHERE id = 7001");
        assertThat(gateway.findPermittedDeploymentsForModel(3001, model)).isEmpty();
        jdbc.update("UPDATE model_provider SET endpoint = NULL WHERE id = 7001");
        jdbc.update("UPDATE models SET name = 'renamed-model' WHERE id = 5001");
        assertThat(gateway.findPermittedDeploymentsForModel(3001, "renamed-model")).isEmpty();
        jdbc.update("UPDATE models SET name = ? WHERE id = 5001", model);
        jdbc.update("UPDATE providers SET base_url = 'https://other.example' WHERE id = 6001");
        assertThat(gateway.findPermittedDeploymentsForModel(3001, model)).isEmpty();

        grantTeamModel(2001, "[5001]");
        setGrant(optIn, false);
        assertThat(gateway.findPermittedDeploymentsForModel(3001, model))
            .extracting(GatewayDeployment::providerId).containsExactly(6001);
    }

    @Test
    void getModelAccess_unknownModelReturns404() throws Exception {
        mvc.perform(get("/admin/models/9999/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isNotFound());
    }

    @Test
    void getModelAccess_returnsProvidersAndEffectiveTeamAccess() throws Exception {
        grantTeamModel(2001, "[5001]");
        grantTeamProvider(2001, "[6001]");

        // Select the seeded teams by id: other test classes may have left
        // extra teams in the shared database (e.g. TeamControllerTest creates
        // one through the API), so index- and count-based assertions are
        // order-dependent.
        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           // Model facts
           .andExpect(jsonPath("$.model.id").value(5001))
           .andExpect(jsonPath("$.model.name").value("gpt-4"))
           // Exactly the one hosting provider, with usage figures
           .andExpect(jsonPath("$.providers.length()").value(1))
           .andExpect(jsonPath("$.providers[0].provider_id").value(6001))
           .andExpect(jsonPath("$.providers[0].name").value("openai-provider"))
           .andExpect(jsonPath("$.providers[0].request_count").value(0))
           .andExpect(jsonPath("$.providers[0].last_request_at").doesNotExist())
           // Team 2001: model + provider grant -> effective; team 2002: nothing
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].team_name").value("test-team"))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].model_grant").value(true))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].provider_grants.length()").value(1))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].provider_grants[0].provider_id").value(6001))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].provider_grants[0].granted").value(true))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].effective_access").value(true))
           .andExpect(jsonPath("$.teams[?(@.team_id==2002)].model_grant").value(false))
           .andExpect(jsonPath("$.teams[?(@.team_id==2002)].provider_grants[0].granted").value(false))
           .andExpect(jsonPath("$.teams[?(@.team_id==2002)].effective_access").value(false))
           // No custom-permission keys in the seed
           .andExpect(jsonPath("$.api_keys.length()").value(0));
    }

    @Test
    void getModelAccess_showsAliasGrantsOfTheCurrentTarget() throws Exception {
        grantTeamProvider(2001, "[6001]");
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        jdbc.update("INSERT INTO api_key_provider_permissions VALUES (3001, 6001)");
        jdbc.update("INSERT INTO model_aliases (id, model_id, alias) VALUES (8001, 5001, 'team-default')");
        jdbc.update("INSERT INTO team_alias_permissions VALUES (2001, 8001)");
        jdbc.update("INSERT INTO api_key_alias_permissions VALUES (3001, 8001)");

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].model_grant").value(false))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].alias_grants[0]").value("team-default"))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].automatic_provider_ids.length()").value(0))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].effective_access").value(true))
           .andExpect(jsonPath("$.teams[?(@.team_id==2002)].alias_grants.length()").value(0))
           .andExpect(jsonPath("$.api_keys.length()").value(1))
           .andExpect(jsonPath("$.api_keys[0].model_grant").value(false))
           .andExpect(jsonPath("$.api_keys[0].alias_grants[0]").value("team-default"))
           .andExpect(jsonPath("$.api_keys[0].effective_access").value(true));

        jdbc.update("UPDATE model_aliases SET model_id = 5002 WHERE id = 8001");
        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].alias_grants.length()").value(0))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].effective_access").value(false))
           .andExpect(jsonPath("$.api_keys[0].alias_grants.length()").value(0))
           .andExpect(jsonPath("$.api_keys[0].effective_access").value(false));
    }

    @Test
    void getModelAccess_flagsOrphanedModelGrant() throws Exception {
        // Model grant without any provider grant: the model can never route.
        grantTeamModel(2001, "[5001]");

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].model_grant").value(true))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].provider_grants[0].granted").value(false))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].effective_access").value(false));
    }

    @Test
    void getModelAccess_modelWithoutHostProviderHasNoProviderColumns() throws Exception {
        grantTeamModel(2001, "[5002]");

        mvc.perform(get("/admin/models/5002/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.providers.length()").value(0))
           // The grant still shows up (and is orphaned), with empty columns.
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].model_grant").value(true))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].provider_grants.length()").value(0))
           .andExpect(jsonPath("$.teams[?(@.team_id==2001)].effective_access").value(false));
    }

    @Test
    void getModelAccess_listsCustomPermissionKeyWithEffectiveAccess() throws Exception {
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());
        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isOk());

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           // Only the custom-permission key shows up; 3002-3004 inherit team grants.
           .andExpect(jsonPath("$.api_keys.length()").value(1))
           .andExpect(jsonPath("$.api_keys[0].key_id").value(3001))
           .andExpect(jsonPath("$.api_keys[0].key_name").value("dev key"))
           .andExpect(jsonPath("$.api_keys[0].is_active").value(true))
           .andExpect(jsonPath("$.api_keys[0].team_id").value(2001))
           .andExpect(jsonPath("$.api_keys[0].team_name").value("test-team"))
           .andExpect(jsonPath("$.api_keys[0].model_grant").value(true))
           .andExpect(jsonPath("$.api_keys[0].provider_grants[0].provider_id").value(6001))
           .andExpect(jsonPath("$.api_keys[0].provider_grants[0].granted").value(true))
           .andExpect(jsonPath("$.api_keys[0].effective_access").value(true));
    }

    @Test
    void getModelAccess_flagsOrphanedKeyGrant() throws Exception {
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.api_keys.length()").value(1))
           .andExpect(jsonPath("$.api_keys[0].model_grant").value(true))
           .andExpect(jsonPath("$.api_keys[0].provider_grants[0].granted").value(false))
           .andExpect(jsonPath("$.api_keys[0].effective_access").value(false));
    }

    @Test
    void getModelAccess_inactiveKeyIsNeverEffective() throws Exception {
        // An inactive key holding both grants still cannot authenticate (request
        // auth looks keys up with is_active = true), so it must never show
        // effective access even though both grants are present.
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true, is_active = false WHERE id = 3001");
        mvc.perform(put("/admin/api-keys/3001/model-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_ids\":[5001]}"))
           .andExpect(status().isOk());
        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isOk());

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.api_keys.length()").value(1))
           .andExpect(jsonPath("$.api_keys[0].is_active").value(false))
           .andExpect(jsonPath("$.api_keys[0].model_grant").value(true))
           .andExpect(jsonPath("$.api_keys[0].provider_grants[0].granted").value(true))
           .andExpect(jsonPath("$.api_keys[0].effective_access").value(false));
    }

    @Test
    void getModelAccess_keyWithOnlyHostProviderGrantIsListed() throws Exception {
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        mvc.perform(put("/admin/api-keys/3001/provider-permissions")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"provider_ids\":[6001]}"))
           .andExpect(status().isOk());

        mvc.perform(get("/admin/models/5001/access").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.api_keys.length()").value(1))
           .andExpect(jsonPath("$.api_keys[0].model_grant").value(false))
           .andExpect(jsonPath("$.api_keys[0].provider_grants[0].granted").value(true))
           .andExpect(jsonPath("$.api_keys[0].effective_access").value(false));
    }

    @Test
    void allLocalIsDynamicPrivacySafeAndKeepsModelSelectionSeparate() throws Exception {
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        addHost(6002, "first-local", "LOCAL");
        addHost(6003, "third-party", "THIRD_PARTY_HARDWARE");
        String matrix = "/admin/models/5001/access";
        String team = "$.teams[?(@.team_id==2001)]";
        String localMode = "/admin/teams/2001/all-local-providers";
        String effective = "/admin/api-keys/3001/effective-model-deployments";

        grantTeamProvider(2001, "[6002]"); // The inherited provider must not double the explicit grant.
        setGrant(localMode, true);
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(team + ".privacy_scope").value("LOCAL"))
            .andExpect(jsonPath(team + ".all_local_providers").value(true))
            .andExpect(jsonPath(team + ".effective_access").value(false));
        setGrant("/admin/teams/2001/model-permissions/5001", true);
        addHost(6004, "later-local", "LOCAL");

        mvc.perform(get(effective).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(2));
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(team + ".provider_grants[?(@.provider_id==6003)].eligible").value(false))
            .andExpect(jsonPath(team + ".provider_grants[?(@.provider_id==6004)].inherited_local").value(true));

        setGrant(localMode, false);
        mvc.perform(get(effective).with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].provider_id").value(6002));
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(team + ".model_grant").value(true));
    }

    @Test
    void reservedWorkerRequiresTeamOptInEvenWithCustomKeyGrants() throws Exception {
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        // The team's privacy rule excludes the unrelated cloud provider.
        addHost(6002, "shared-worker", "LOCAL");
        addHost(6003, "reserved-worker", "LOCAL");
        jdbc.update("UPDATE providers SET reserved = true WHERE id = 6003");
        var gateway = new GatewayDeploymentRepository(new NamedParameterJdbcTemplate(jdbc));
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        setGrant("/admin/teams/2001/all-local-providers", true);
        setGrant("/admin/teams/2001/model-permissions/5001", true);
        setGrant("/admin/api-keys/3001/model-permissions/5001", true);

        String modelAccess = "/admin/models/5001/access";
        String teamGrant = "$.teams[?(@.team_id==2001)].provider_grants[?(@.provider_id==6003)]";
        String customGrant = "$.api_keys[?(@.key_id==3001)].provider_grants[?(@.provider_id==6003)]";
        String key = "/admin/api-keys/3001";
        String deployments = key + "/effective-model-deployments";
        mvc.perform(get(modelAccess).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(teamGrant + ".eligible").value(true))
            .andExpect(jsonPath(teamGrant + ".inherited_local").value(false))
            .andExpect(jsonPath(teamGrant + ".granted").value(false))
            .andExpect(jsonPath(customGrant + ".reserved_blocked").value(true));
        mvc.perform(get(key + "/permission-catalog").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$[?(@.id==6003)]").isEmpty());
        mvc.perform(put(key + "/provider-permissions/6003").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"enabled\":true}")).andExpect(status().isForbidden());
        mvc.perform(put(key + "/provider-permissions").with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"provider_ids\":[6003]}")).andExpect(status().isForbidden());

        // A stale/custom grant by itself is inert at request-time, even if
        // written directly before the provider was reserved.
        jdbc.update("INSERT INTO api_key_provider_permissions (api_key_id, provider_id) VALUES (3001, 6003)");
        mvc.perform(get(deployments).with(TestJwt.logosAdmin())).andExpect(jsonPath("$").isEmpty());
        org.assertj.core.api.Assertions.assertThat(gateway.findPermittedDeploymentsForModel(3001, "gpt-4")).isEmpty();
        mvc.perform(get("/admin/teams/2001/provider-permissions?effective=true").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$.length()").value(1)).andExpect(jsonPath("$[0]").value(6002));

        // A standalone key cannot use the opt-in of somebody else's team.
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3002");
        jdbc.update("INSERT INTO api_key_model_permissions (api_key_id, model_id) VALUES (3002, 5001)");
        jdbc.update("INSERT INTO api_key_provider_permissions (api_key_id, provider_id) VALUES (3002, 6003)");
        grantTeamProvider(2001, "[6003]");
        mvc.perform(get("/admin/api-keys/3002/effective-model-deployments").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$").isEmpty());
        mvc.perform(get(deployments).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$.length()").value(1)).andExpect(jsonPath("$[0].provider_id").value(6003));
        org.assertj.core.api.Assertions.assertThat(gateway.findPermittedDeploymentsForModel(3001, "gpt-4"))
            .extracting(GatewayDeployment::providerId).containsExactly(6003);
        mvc.perform(get(modelAccess).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(teamGrant + ".granted").value(true))
            .andExpect(jsonPath(teamGrant + ".inherited_local").value(false))
            .andExpect(jsonPath(customGrant + ".reserved_blocked").value(false));
        mvc.perform(get("/admin/api-keys/3003/effective-model-deployments").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$[?(@.provider_id==6003)].provider_id").value(6003));

        grantTeamProvider(2001, "[]");
        mvc.perform(get(deployments).with(TestJwt.logosAdmin())).andExpect(jsonPath("$").isEmpty());
        mvc.perform(get("/admin/api-keys/3003/effective-model-deployments").with(TestJwt.logosAdmin()))
            .andExpect(jsonPath("$[?(@.provider_id==6003)]").isEmpty());
        org.junit.jupiter.api.Assertions.assertEquals(1, jdbc.queryForObject(
            "SELECT count(*) FROM api_key_provider_permissions WHERE api_key_id = 3001 AND provider_id = 6003", Integer.class));
    }

    @Test
    void customKeysCanBeConfiguredFromEmptyWithoutChangingTeamDefaults() throws Exception {
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = 2001");
        addHost(6002, "local-worker", "LOCAL");
        addHost(6003, "third-party", "THIRD_PARTY_HARDWARE");
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = 3001");
        String matrix = "/admin/models/5001/access";
        String key = "$.api_keys[?(@.key_id==3001)]";
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(key + ".model_grant").value(false))
            .andExpect(jsonPath(key + ".provider_grants[?(@.provider_id==6003)].eligible").value(false));

        String grants = "/admin/api-keys/3001/provider-permissions/";
        mvc.perform(put(grants + "6003").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"enabled\":true}")).andExpect(status().isForbidden());
        setGrant(grants + "6002", true);
        setGrant("/admin/api-keys/3001/model-permissions/5001", true);
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(key + ".effective_access").value(true))
            .andExpect(jsonPath("$.teams[?(@.team_id==2001)].effective_access").value(false));
        setGrant(grants + "6002", false);
        mvc.perform(get(matrix).with(TestJwt.logosAdmin()))
            .andExpect(jsonPath(key + ".effective_access").value(false));
    }

    private void addHost(int id, String name, String privacy) {
        jdbc.update("""
            INSERT INTO providers (id, name, provider_type, privacy_level, auth_name, auth_format)
            VALUES (?, ?, 'logosnode', CAST(? AS threshold_enum), 'Authorization', 'Bearer {}')
            """, id, name, privacy);
        jdbc.update("INSERT INTO model_provider (provider_id, model_id) VALUES (?, 5001)", id);
    }

    private void setGrant(String path, boolean enabled) throws Exception {
        mvc.perform(put(path).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"enabled\":" + enabled + "}"))
            .andExpect(status().isNoContent());
    }

}
