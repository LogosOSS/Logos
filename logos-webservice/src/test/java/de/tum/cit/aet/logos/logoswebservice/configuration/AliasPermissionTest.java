package de.tum.cit.aet.logos.logoswebservice.configuration;

import java.util.List;
import java.util.Map;

import org.junit.jupiter.api.BeforeEach;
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
import org.springframework.test.web.servlet.request.MockHttpServletRequestBuilder;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorNotificationService;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

/**
 * Grants on a model alias give access to the model that currently carries the
 * alias. Moving the alias moves the access; deleting it deletes the grants.
 * The deployment views keep the privacy scope and reserved providers in force.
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
@Sql(scripts = {"/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class AliasPermissionTest {

    private static final int TEAM = 2001;
    private static final int KEY = 3001;
    private static final int ALIAS = 8001;

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @MockitoBean JwtDecoder jwtDecoder;
    @MockitoBean OrchestratorNotificationService orchestratorNotifications;

    /**
     * 5001 runs on the cloud provider 6001, 5002 on the local worker 6002 and
     * 5003 only on the reserved local worker 6003. The alias starts on 5001.
     */
    @BeforeEach
    void seedDeployments() {
        jdbc.update("DELETE FROM permission_audit_log");
        jdbc.update("DELETE FROM audit_log WHERE target_type = 'model_alias'");
        jdbc.update("""
            INSERT INTO providers (id, name, provider_type, privacy_level, auth_name, auth_format)
            VALUES (6002, 'local-worker-a', 'logosnode', 'LOCAL', 'Authorization', 'Bearer {}')
            """);
        jdbc.update("""
            INSERT INTO providers (id, name, provider_type, privacy_level, auth_name, auth_format, reserved)
            VALUES (6003, 'reserved-worker-b', 'logosnode', 'LOCAL', 'Authorization', 'Bearer {}', true)
            """);
        jdbc.update("""
            INSERT INTO models (id, name, weight_latency, weight_accuracy, weight_cost, weight_quality, tags, description)
            VALUES (5003, 'reserved-model', 0, 0, 0, 0, '', '')
            """);
        jdbc.update("INSERT INTO model_provider (id, provider_id, model_id) VALUES (7002, 6002, 5002)");
        jdbc.update("INSERT INTO model_provider (id, provider_id, model_id) VALUES (7003, 6003, 5003)");
        jdbc.update("INSERT INTO model_aliases (id, model_id, alias) VALUES (?, 5001, 'team-default')", ALIAS);
    }

    @Test
    void teamAliasGrantFollowsTheAliasForKeysWithoutCustomPermissions() throws Exception {
        jdbc.update("INSERT INTO team_provider_permissions VALUES (2001, 6001), (2001, 6002)");

        mvc.perform(grant("/admin/teams/" + TEAM, true).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());
        mvc.perform(get("/admin/teams/" + TEAM + "/alias-permissions").with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$[0]").value(ALIAS));
        assertThat(keyDeployments(KEY)).containsExactly("5001/6001");
        mvc.perform(get("/admin/api-keys/" + KEY + "/effective-model-deployments").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$[0].model_name").value("gpt-4"));

        moveAlias("TEAM-DEFAULT", 5002).andExpect(status().isOk())
            .andExpect(jsonPath("$.alias_id").value(ALIAS))
            .andExpect(jsonPath("$.from_model_id").value(5001))
            .andExpect(jsonPath("$.model_id").value(5002));

        assertThat(keyDeployments(KEY)).containsExactly("5002/6002");
        assertThat(jdbc.queryForObject("SELECT model_id FROM model_aliases WHERE id = ?", Integer.class, ALIAS))
            .isEqualTo(5002);
        assertThat(jdbc.queryForList("SELECT alias_id FROM team_alias_permissions WHERE team_id = ?",
            Integer.class, TEAM)).containsExactly(ALIAS);

        // Removing the alias in the model editor deletes its grants and the access.
        mvc.perform(post("/logosdb/update_model_info").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"model_id\":5002,\"aliases\":[]}"))
            .andExpect(status().isOk());
        assertThat(jdbc.queryForObject("SELECT COUNT(*) FROM team_alias_permissions", Integer.class)).isZero();
        assertThat(keyDeployments(KEY)).isEmpty();
    }

    @Test
    void customKeyAliasGrantKeepsThePrivacyScopeAndReservedProviders() throws Exception {
        jdbc.update("UPDATE teams SET privacy_scope = 'LOCAL' WHERE id = ?", TEAM);
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = ?", KEY);
        jdbc.update("INSERT INTO api_key_provider_permissions VALUES (3001, 6001), (3001, 6002), (3001, 6003)");

        // The alias target runs only on a cloud provider outside the LOCAL scope.
        mvc.perform(get("/admin/api-keys/" + KEY + "/permission-catalog/aliases").with(TestJwt.adminUser()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[0].alias").value("team-default"))
            .andExpect(jsonPath("$[0].model_name").value("gpt-4"))
            .andExpect(jsonPath("$[0].in_scope").value(false));
        mvc.perform(grant("/admin/api-keys/" + KEY, true).with(TestJwt.adminUser()))
            .andExpect(status().isForbidden());

        moveAlias("team-default", 5002).andExpect(status().isOk());
        mvc.perform(grant("/admin/api-keys/" + KEY, true).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());
        assertThat(keyDeployments(KEY)).containsExactly("5002/6002");
        mvc.perform(get("/admin/api-keys/" + KEY + "/alias-permissions").with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$[0]").value(ALIAS));

        // Moving the alias out of the privacy scope keeps the grant but gives no access.
        moveAlias("team-default", 5001).andExpect(status().isOk());
        assertThat(keyDeployments(KEY)).isEmpty();
        assertThat(jdbc.queryForObject("SELECT COUNT(*) FROM api_key_alias_permissions", Integer.class)).isOne();

        // A reserved worker needs an explicit provider grant of the key's team.
        moveAlias("team-default", 5003).andExpect(status().isOk());
        assertThat(keyDeployments(KEY)).isEmpty();
        jdbc.update("INSERT INTO team_provider_permissions VALUES (2001, 6003)");
        assertThat(keyDeployments(KEY)).containsExactly("5003/6003");

        mvc.perform(grant("/admin/api-keys/" + KEY, false).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());
        assertThat(keyDeployments(KEY)).isEmpty();
    }

    @Test
    void customKeyWithADirectAndAnAliasGrantHasOneRowPerDeployment() throws Exception {
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = ?", KEY);
        jdbc.update("INSERT INTO api_key_provider_permissions VALUES (3001, 6001)");
        jdbc.update("INSERT INTO api_key_model_permissions VALUES (3001, 5001)");
        jdbc.update("INSERT INTO api_key_alias_permissions VALUES (3001, ?)", ALIAS);

        assertThat(keyDeployments(KEY)).containsExactly("5001/6001");
    }

    @Test
    void aliasGrantsRequireTeamOwnershipAndACustomKey() throws Exception {
        mvc.perform(grant("/admin/teams/" + TEAM, true).with(TestJwt.testUser()))
            .andExpect(status().isForbidden());
        mvc.perform(get("/admin/teams/" + TEAM + "/permission-catalog/aliases").with(TestJwt.testUser()))
            .andExpect(status().isForbidden());
        // Key 3001 uses the team's permissions, so it has no custom grants to edit.
        mvc.perform(grant("/admin/api-keys/" + KEY, true).with(TestJwt.logosAdmin()))
            .andExpect(status().isNotFound());
        mvc.perform(put("/admin/teams/" + TEAM + "/alias-permissions/9999").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"enabled\":true}"))
            .andExpect(status().isNotFound());
    }

    @Test
    void moveKeepsTheAliasIdentityAndItsCollisionRules() throws Exception {
        jdbc.update("INSERT INTO team_alias_permissions VALUES (2001, ?)", ALIAS);

        mvc.perform(post("/logosdb/move_model_alias").with(TestJwt.adminUser())
                .contentType("application/json").content("{\"alias\":\"team-default\",\"model_id\":5002}"))
            .andExpect(status().isForbidden());
        moveAlias("unknown-alias", 5002).andExpect(status().isNotFound());
        moveAlias("team-default", 9999).andExpect(status().isNotFound());
        moveAlias(" ", 5002).andExpect(status().isBadRequest());
        moveAlias("team-default", 5001).andExpect(status().isOk()).andExpect(jsonPath("$.from_model_id").value(5001));
        org.mockito.Mockito.verifyNoInteractions(orchestratorNotifications);

        // Rows written around the name checks cannot be moved into a collision.
        jdbc.update("INSERT INTO model_aliases (id, model_id, alias) VALUES (8002, 5002, 'GPT-4')");
        moveAlias("gpt-4", 5003).andExpect(status().isBadRequest());

        moveAlias("team-default", 5002).andExpect(status().isOk());
        org.mockito.Mockito.verify(orchestratorNotifications).notifyRefresh(true);
        assertThat(jdbc.queryForList("SELECT id, model_id FROM model_aliases WHERE alias = 'team-default'"))
            .containsExactly(Map.of("id", ALIAS, "model_id", 5002));
        assertThat(jdbc.queryForObject("SELECT COUNT(*) FROM team_alias_permissions WHERE alias_id = ?",
            Integer.class, ALIAS)).isOne();
        assertThat(jdbc.queryForList("SELECT action FROM audit_log WHERE target_type = 'model_alias' AND target_id = ? ORDER BY id",
            String.class, String.valueOf(ALIAS))).containsExactly("model.alias_assigned", "model.alias_moved");

        mvc.perform(post("/logosdb/get_model_aliases").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[1].alias").value("team-default"))
            .andExpect(jsonPath("$[1].model_name").value("gpt-3.5"))
            .andExpect(jsonPath("$[1].team_grants").value(1))
            .andExpect(jsonPath("$[1].key_grants").value(0));
        mvc.perform(post("/logosdb/get_model_aliases").with(TestJwt.adminUser())
                .contentType("application/json").content("{}"))
            .andExpect(status().isForbidden());
    }

    @Test
    void globalAliasHistoryIsVisibleOnlyInTheLogosAdminAuditLog() throws Exception {
        moveAlias("TEAM-DEFAULT", 5002).andExpect(status().isOk());
        mvc.perform(get("/admin/audit-log").with(TestJwt.logosAdmin()).param("limit", "1"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[0].action").value("model.alias_moved"))
            .andExpect(jsonPath("$[0].occurred_at").exists())
            .andExpect(jsonPath("$[0].actor_username").value("logosadmin"))
            .andExpect(jsonPath("$[0].before_state.alias").value("team-default"))
            .andExpect(jsonPath("$[0].before_state.model_id").value(5001))
            .andExpect(jsonPath("$[0].before_state.model_name").value("gpt-4"))
            .andExpect(jsonPath("$[0].after_state.alias").value("team-default"))
            .andExpect(jsonPath("$[0].after_state.model_id").value(5002))
            .andExpect(jsonPath("$[0].after_state.model_name").value("gpt-3.5"));

        mvc.perform(get("/admin/audit-log")).andExpect(status().isUnauthorized());
        mvc.perform(get("/admin/audit-log").with(TestJwt.testUser())).andExpect(status().isForbidden());
        mvc.perform(get("/admin/audit-log").with(TestJwt.adminUser())).andExpect(status().isForbidden());
        mvc.perform(get("/admin/audit-log").with(TestJwt.adminUser()).param("team_id", String.valueOf(TEAM)))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[?(@.target_type == 'model_alias')]").isEmpty());
    }

    @Test
    void modelEditRecordsTheInitialAliasBindingOnceWithItsActor() throws Exception {
        for (int attempt = 0; attempt < 2; attempt++) {
            mvc.perform(post("/logosdb/update_model_info").with(TestJwt.logosAdmin())
                    .contentType("application/json").content("{\"model_id\":5002,\"aliases\":[\"review-default\"]}"))
                .andExpect(status().isOk());
        }
        assertThat(jdbc.queryForList("""
            SELECT actor_role, after_state->>'model_name' AS model FROM audit_log
            WHERE action = 'model.alias_assigned' AND after_state->>'alias' = 'review-default'
            """)).containsExactly(Map.of("actor_role", "logos_admin", "model", "gpt-3.5"));

        mvc.perform(post("/logosdb/update_model_info").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{\"model_id\":5002,\"aliases\":[]}"))
            .andExpect(status().isOk());
        assertThat(jdbc.queryForList("""
            SELECT actor_role, before_state->>'model_name' AS model FROM audit_log
            WHERE action = 'model.alias_removed' AND before_state->>'alias' = 'review-default'
            """)).containsExactly(Map.of("actor_role", "logos_admin", "model", "gpt-3.5"));
    }

    @Test
    void modelEditMovesStagedAliasesInTheSameTransaction() throws Exception {
        jdbc.update("INSERT INTO team_alias_permissions VALUES (2001, ?)", ALIAS);

        // A rejected edit rolls the staged move back.
        mvc.perform(post("/logosdb/update_model_info").with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_id\":5002,\"name\":\"reserved-model\","
                    + "\"aliases\":[\"team-default\"],\"move_aliases\":[\"team-default\"]}"))
            .andExpect(status().isBadRequest());
        assertThat(jdbc.queryForObject("SELECT model_id FROM model_aliases WHERE id = ?", Integer.class, ALIAS))
            .isEqualTo(5001);
        assertThat(jdbc.queryForObject(
            "SELECT COUNT(*) FROM audit_log WHERE action = 'model.alias_moved'", Integer.class)).isZero();

        mvc.perform(post("/logosdb/update_model_info").with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_id\":5002,\"aliases\":[\"team-default\"],\"move_aliases\":[\"TEAM-DEFAULT\"]}"))
            .andExpect(status().isOk());
        assertThat(jdbc.queryForList("SELECT id, model_id FROM model_aliases WHERE alias = 'team-default'"))
            .containsExactly(Map.of("id", ALIAS, "model_id", 5002));
        assertThat(jdbc.queryForObject("SELECT COUNT(*) FROM team_alias_permissions WHERE alias_id = ?",
            Integer.class, ALIAS)).isOne();
        assertThat(jdbc.queryForList("SELECT action FROM audit_log WHERE target_type = 'model_alias' AND target_id = ? ORDER BY id",
            String.class, String.valueOf(ALIAS))).containsExactly("model.alias_assigned", "model.alias_moved");
    }

    @Test
    void aliasGrantsAreAuditedIncludingCascadeDeletion() throws Exception {
        jdbc.update("UPDATE api_keys SET use_custom_permissions = true WHERE id = ?", KEY);

        mvc.perform(grant("/admin/teams/" + TEAM, true).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());
        mvc.perform(grant("/admin/api-keys/" + KEY, true).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());
        mvc.perform(grant("/admin/teams/" + TEAM, false).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());
        mvc.perform(grant("/admin/teams/" + TEAM, true).with(TestJwt.adminUser()))
            .andExpect(status().isNoContent());

        List<Map<String, Object>> direct = events();
        assertThat(direct).hasSize(4).allSatisfy(row -> assertThat(row)
            .containsEntry("target_type", "alias").containsEntry("target_id", ALIAS)
            .containsEntry("target_name", "team-default").containsEntry("cause", "direct")
            .containsEntry("actor_user_id", 1002).containsEntry("team_id", TEAM));
        assertThat(direct).extracting(row -> row.get("scope_type") + ":" + row.get("action"))
            .containsExactly("team:grant", "api_key:grant", "team:revoke", "team:grant");

        jdbc.update("DELETE FROM permission_audit_log");
        jdbc.update("DELETE FROM model_aliases WHERE id = ?", ALIAS);
        assertThat(events()).hasSize(2).allSatisfy(row -> assertThat(row)
            .containsEntry("target_type", "alias").containsEntry("target_name", "team-default")
            .containsEntry("action", "revoke").containsEntry("cause", "cascade")
            .containsEntry("actor_role", "system").containsEntry("team_id", TEAM));
    }

    @Test
    void deletingTheModelOfAnAliasRecordsItsGrantsAsCascade() {
        jdbc.update("INSERT INTO team_alias_permissions VALUES (2001, ?)", ALIAS);
        jdbc.update("DELETE FROM permission_audit_log");
        jdbc.update("DELETE FROM model_provider WHERE model_id = 5001");
        jdbc.update("DELETE FROM models WHERE id = 5001");

        assertThat(jdbc.queryForObject("""
            SELECT before_state->>'model_name' FROM audit_log
            WHERE action = 'model.alias_removed' AND target_id = ?
            """, String.class, String.valueOf(ALIAS))).isEqualTo("gpt-4");
        assertThat(events()).singleElement().satisfies(row -> assertThat(row)
            .containsEntry("target_type", "alias").containsEntry("target_name", "team-default")
            .containsEntry("scope_name", "test-team").containsEntry("cause", "cascade"));
        assertThat(jdbc.queryForObject("SELECT COUNT(*) FROM model_aliases", Integer.class)).isZero();
    }

    private MockHttpServletRequestBuilder grant(String scope, boolean enabled) {
        return put(scope + "/alias-permissions/" + ALIAS)
            .contentType("application/json").content("{\"enabled\":" + enabled + "}");
    }

    private org.springframework.test.web.servlet.ResultActions moveAlias(String alias, int modelId) throws Exception {
        return mvc.perform(post("/logosdb/move_model_alias").with(TestJwt.logosAdmin())
            .contentType("application/json")
            .content("{\"alias\":\"" + alias + "\",\"model_id\":" + modelId + "}"));
    }

    private List<String> keyDeployments(int keyId) {
        return jdbc.queryForList("""
            SELECT model_id || '/' || provider_id FROM allowed_key_model_deployments
            WHERE api_key_id = ? ORDER BY model_id, provider_id
            """, String.class, keyId);
    }

    private List<Map<String, Object>> events() {
        return jdbc.queryForList("SELECT * FROM permission_audit_log ORDER BY id");
    }
}
