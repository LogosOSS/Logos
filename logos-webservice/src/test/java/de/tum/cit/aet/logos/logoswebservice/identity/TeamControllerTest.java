package de.tum.cit.aet.logos.logoswebservice.identity;

import static org.assertj.core.api.Assertions.assertThat;
import static org.hamcrest.Matchers.contains;

import com.jayway.jsonpath.JsonPath;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import static org.mockito.Mockito.when;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.context.jdbc.SqlMergeMode;
import org.springframework.test.web.servlet.MockMvc;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.delete;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.patch;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.content;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import static org.mockito.Mockito.when;
import org.junit.jupiter.api.BeforeEach;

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
@Sql(scripts = "/sql/seed-identity.sql", executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = "/sql/cleanup-identity.sql", executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class TeamControllerTest {

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @MockitoBean JwtDecoder jwtDecoder;

    @BeforeEach
    void setUp() {
        when(jwtDecoder.decode("dev-key-1")).thenReturn(TestJwt.testUserJwt());
        when(jwtDecoder.decode("admin-key-1")).thenReturn(TestJwt.adminJwt());
    }

    @Test
    void teamPrivacyRequiresAnExplicitChoiceAndOnlyALogosAdminCanChangeIt() throws Exception {
        mvc.perform(post("/teams").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"name\":\"untargeted\"}")).andExpect(status().isBadRequest());
        mvc.perform(patch("/teams/2001/privacy").with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"privacy_scope\":\"WORLDWIDE\"}")).andExpect(status().isForbidden());
        mvc.perform(patch("/teams/2001/privacy").with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"privacy_scope\":\"EU\"}")).andExpect(status().isOk());
        mvc.perform(get("/teams/2001/members").with(TestJwt.adminUser())).andExpect(status().isOk())
            .andExpect(jsonPath("$.team.privacy_scope").value("EU"));
    }

    @Test
    void listTeams_returns_teams_for_admin() throws Exception {
        mvc.perform(get("/teams").with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray());
    }

    // The method-scoped fixture adds a case pair ("beta-team" id 2003,
    // "Beta-Team" id 2004, inserted in the opposite order): equal names
    // ignore case, so the assertion fails if the sort is case-sensitive or
    // if the id tiebreak is missing (a stable sort would keep the physical
    // row order).
    @Test
    @SqlMergeMode(SqlMergeMode.MergeMode.MERGE)
    @Sql(scripts = "/sql/seed-team-ordering.sql", executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
    @Sql(scripts = "/sql/cleanup-team-ordering.sql", executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
    void listTeams_is_sorted_by_name() throws Exception {
        mvc.perform(get("/teams").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[*].name", contains("beta-team", "Beta-Team", "kc-team", "test-team")));
    }

    @Test
    void listTeams_requires_admin() throws Exception {
        mvc.perform(get("/teams").with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void createTeam_returns_new_team() throws Exception {
        mvc.perform(post("/teams")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"name\":\"new-team\",\"privacy_scope\":\"LOCAL\",\"owner_ids\":[]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.name").value("new-team"));
    }

    // A team created through the API defaults to 60 rpm / 100000 tpm for both
    // cloud and local, and a zero default key budget.
    @Test
    void createTeam_applies_default_limits_and_zero_budget() throws Exception {
        String response = mvc.perform(post("/teams")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"name\":\"default-limits-team\",\"privacy_scope\":\"LOCAL\"}"))
           .andExpect(status().isOk())
           .andReturn().getResponse().getContentAsString();
        int teamId = JsonPath.read(response, "$.id");
        mvc.perform(get("/teams/" + teamId + "/members").with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.team.default_cloud_rpm_limit").value(60))
           .andExpect(jsonPath("$.team.default_cloud_tpm_limit").value(100000))
           .andExpect(jsonPath("$.team.default_local_rpm_limit").value(60))
           .andExpect(jsonPath("$.team.default_local_tpm_limit").value(100000))
           .andExpect(jsonPath("$.team.default_monthly_budget_micro_cents").value(0));
    }

    @Test
    void getTeamMembers_returns_team_detail() throws Exception {
        mvc.perform(get("/teams/2001/members").with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.team").exists())
           .andExpect(jsonPath("$.team.priority").value((Object) null))
           .andExpect(jsonPath("$.members").isArray());
    }

    @Test
    void getTeamMembers_excludes_inactive_members() throws Exception {
        mvc.perform(get("/teams/2001/members").with(TestJwt.adminUser()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.members[?(@.username == 'testuser')]").isNotEmpty())
           .andExpect(jsonPath("$.members[?(@.username == 'inactiveuser')]").isEmpty());
    }

    @Test
    void deleteTeamMember_succeeds_for_logos_admin() throws Exception {
        mvc.perform(delete("/teams/2001/members/1001")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
    }

    @Test
    void deleteTeam_succeeds_for_logos_admin() throws Exception {
        mvc.perform(delete("/teams/2001").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
    }

    @Test
    void deleteTeam_forbidden_for_developer() throws Exception {
        mvc.perform(delete("/teams/2001").with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void updateTeamLimits_succeeds_for_owner() throws Exception {
        mvc.perform(patch("/teams/2001")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"default_cloud_rpm_limit\":100}"))
           .andExpect(status().isOk());
    }

    @Test
    void budgetPatchDistinguishesZeroUnlimitedAndOmittedFields() throws Exception {
        patchLimits("""
            {"team_monthly_budget_micro_cents":0,"default_monthly_budget_micro_cents":0}
            """);
        patchLimits("""
            {"show_on_public_stats":true}
            """);
        assertBudgets(0, 0);

        patchLimits("""
            {"team_monthly_budget_micro_cents":null}
            """);
        assertBudgets(null, 0);
        patchLimits("""
            {"team_monthly_budget_micro_cents":500,"default_monthly_budget_micro_cents":null}
            """);
        assertBudgets(500, null);
        patchLimits("""
            {"default_monthly_budget_micro_cents":125}
            """);
        assertBudgets(500, 125);
    }

    @Test
    void invalidBudgetsCannotClearLimits() throws Exception {
        patchLimits("""
            {"team_monthly_budget_micro_cents":500,"default_monthly_budget_micro_cents":125}
            """);
        for (String invalid : new String[]{"-1", "0.5", "\"\"", "\"null\"", "9223372036854775808"}) {
            mvc.perform(patch("/teams/2001").with(TestJwt.adminUser()).contentType("application/json")
                    .content("{\"default_monthly_budget_micro_cents\":null,\"team_monthly_budget_micro_cents\":" + invalid + "}"))
                .andExpect(status().isBadRequest());
        }
        mvc.perform(patch("/teams/2001").with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"default_monthly_budget_micro_cents\":-1}"))
            .andExpect(status().isBadRequest());
        assertBudgets(500, 125);
    }

    private void patchLimits(String body) throws Exception {
        mvc.perform(patch("/teams/2001").with(TestJwt.adminUser()).contentType("application/json").content(body))
            .andExpect(status().isOk());
    }

    private void assertBudgets(Integer teamBudget, Integer defaultBudget) throws Exception {
        mvc.perform(get("/teams/2001/members").with(TestJwt.adminUser()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.team.team_monthly_budget_micro_cents").value(teamBudget))
            .andExpect(jsonPath("$.team.default_monthly_budget_micro_cents").value(defaultBudget));
    }

    @Test
    void updateTeamName_succeeds_for_owner() throws Exception {
        mvc.perform(patch("/teams/2001/name")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"name\":\"renamed-team\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.name").value("renamed-team"));
    }

    @Test
    void addMember_succeeds_for_owner() throws Exception {
        mvc.perform(post("/teams/2001/members")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"user_id\":1003,\"is_owner\":false}"))
           .andExpect(status().isOk());
    }

    @Test
    void ownerCanAddAnUnlistedMemberByExactEmailWithoutSeeingOtherTeams() throws Exception {
        mvc.perform(get("/users").with(TestJwt.adminUser()))
            .andExpect(jsonPath("$[?(@.username == 'kcmember')]").isEmpty());

        mvc.perform(post("/teams/2001/members").with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"email\":\"  KcMember@Test.com  \"}"))
            .andExpect(status().isOk())
            .andExpect(content().string("{\"message\":\"Member added\"}"));

        mvc.perform(get("/users").with(TestJwt.adminUser()))
            .andExpect(jsonPath("$[?(@.username == 'kcmember')].teams[?(@.name == 'test-team')]").isNotEmpty())
            .andExpect(jsonPath("$[?(@.username == 'kcmember')].teams[?(@.name == 'kc-team')]").isEmpty());
        assertThat(jdbc.queryForObject("SELECT is_owner FROM team_members WHERE user_id = 1006 AND team_id = 2001",
                Boolean.class)).isFalse();
        assertThat(jdbc.queryForObject("""
            SELECT count(*) FROM api_keys
            WHERE user_id = 1006 AND team_id = 2001 AND key_type = 'developer' AND is_active
            """, Integer.class)).isOne();
    }

    @Test
    void ownerCanAddAnotherAdminAsAnOwnerByEmail() throws Exception {
        jdbc.update("UPDATE users SET role = 'app_admin' WHERE id = 1006");
        mvc.perform(post("/teams/2001/members").with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"email\":\"kcmember@test.com\",\"is_owner\":true}"))
            .andExpect(status().isOk());
        assertThat(jdbc.queryForObject("SELECT is_owner FROM team_members WHERE user_id = 1006 AND team_id = 2001",
                Boolean.class)).isTrue();
    }

    @Test
    void addingByEmailRequiresTeamManagementAccessBeforeLookup() throws Exception {
        for (String email : new String[]{"manual@test.com", "unknown@test.com"}) {
            mvc.perform(post("/teams/2002/members").with(TestJwt.adminUser()).contentType("application/json")
                    .content("{\"email\":\"" + email + "\"}"))
                .andExpect(status().isForbidden());
        }
        mvc.perform(post("/teams/2001/members").with(TestJwt.testUser()).contentType("application/json")
                .content("{\"email\":\"manual@test.com\"}"))
            .andExpect(status().isForbidden());
        assertThat(jdbc.queryForObject("SELECT count(*) FROM team_members WHERE user_id = 1005", Integer.class)).isZero();
    }

    @Test
    void invalidMembershipRequestsDoNotDiscloseAccountDetailsOrPromoteMembers() throws Exception {
        jdbc.update("UPDATE users SET is_active = false WHERE id = 1006");
        jdbc.update("UPDATE users SET email = 'admin-member@test.com' WHERE id = 1003");
        for (String body : new String[]{
                "{}", "{\"email\":\"  \"}", "{\"email\":\"unknown@test.com\"}", "{\"email\":\"%@test.com\"}",
                "{\"user_id\":1005,\"email\":\"manual@test.com\"}", "{\"email\":\"kcmember@test.com\"}",
                "{\"email\":\"manual@test.com\",\"is_owner\":true}",
                "{\"email\":\"admin-member@test.com\",\"is_owner\":true}"}) {
            mvc.perform(post("/teams/2001/members").with(TestJwt.adminUser()).contentType("application/json")
                    .content(body))
                .andExpect(status().isBadRequest())
                .andExpect(content().string("{\"detail\":\"Could not add member\"}"));
        }
        assertThat(jdbc.queryForObject("SELECT is_owner FROM team_members WHERE user_id = 1003 AND team_id = 2001",
                Boolean.class)).isFalse();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM team_members WHERE team_id = 2001 AND user_id IN (1005, 1006)",
                Integer.class)).isZero();
    }

    @Test
    void updateMember_requires_logos_admin() throws Exception {
        mvc.perform(patch("/teams/2001/members/1001")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"is_owner\":false}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void updateMember_succeeds_for_logos_admin() throws Exception {
        mvc.perform(patch("/teams/2001/members/1001")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"is_owner\":false}"))
           .andExpect(status().isOk());
    }

    // Team queue priority is a platform-level decision, so only logos admins
    // may set it; app admins (even team owners) and developers must not.

    @Test
    void updateTeamPriority_succeeds_for_logos_admin() throws Exception {
        mvc.perform(patch("/teams/2001/priority")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"priority\":7}"))
           .andExpect(status().isOk());
        mvc.perform(get("/teams").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[?(@.id == 2001)].priority").value(7));
    }

    @Test
    void updateTeamPriority_forbidden_for_app_admin() throws Exception {
        mvc.perform(patch("/teams/2001/priority")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"priority\":7}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void updateTeamPriority_forbidden_for_developer() throws Exception {
        mvc.perform(patch("/teams/2001/priority")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"priority\":7}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void updateTeamPriority_rejects_out_of_range() throws Exception {
        for (String value : new String[]{"0", "11", "-1"}) {
            mvc.perform(patch("/teams/2001/priority")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"priority\":" + value + "}"))
               .andExpect(status().isBadRequest());
        }
    }

    @Test
    void updateTeamPriority_null_resets_to_unset() throws Exception {
        mvc.perform(patch("/teams/2001/priority")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"priority\":7}"))
           .andExpect(status().isOk());
        mvc.perform(patch("/teams/2001/priority")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"priority\":null}"))
           .andExpect(status().isOk());
        mvc.perform(get("/teams").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[?(@.id == 2001)].priority").value((Object) null));
    }

    @Test
    void updateTeamPriority_not_found_for_unknown_team() throws Exception {
        mvc.perform(patch("/teams/9999/priority")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"priority\":7}"))
           .andExpect(status().isNotFound());
    }

    // Owners must hold the app_admin or logos_admin role: the team-management
    // endpoints and UI are gated on those roles, so an app_developer owner
    // could never manage the team they own. Every path that grants ownership
    // has to reject developers.

    @Test
    void addMember_rejects_developer_as_owner() throws Exception {
        mvc.perform(post("/teams/2001/members")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"user_id\":1005,\"is_owner\":true}"))
           .andExpect(status().isConflict());
    }

    @Test
    void addMember_allows_admin_as_owner() throws Exception {
        mvc.perform(post("/teams/2002/members")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"user_id\":1002,\"is_owner\":true}"))
           .andExpect(status().isOk());
    }

    @Test
    void updateMember_rejects_developer_promotion_to_owner() throws Exception {
        mvc.perform(patch("/teams/2002/members/1006")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"is_owner\":true}"))
           .andExpect(status().isConflict());
    }

    @Test
    void createTeam_rejects_developer_owner() throws Exception {
        mvc.perform(post("/teams")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"dev-owned-team\",\"privacy_scope\":\"LOCAL\",\"owner_ids\":[1005]}"))
           .andExpect(status().isConflict());
        // The rejected create must not leak a half-baked team.
        mvc.perform(get("/teams").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$[?(@.name == 'dev-owned-team')]").isEmpty());
    }

    @Test
    void listMyTeams_returns_teams_for_developer() throws Exception {
        when(jwtDecoder.decode("dev-key-1")).thenReturn(TestJwt.testUserJwt());
        mvc.perform(get("/teams/mine").header("logos-key", "dev-key-1"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$[0].name").value("test-team"))
           .andExpect(jsonPath("$[0].is_caller_owner").value(true))
           .andExpect(jsonPath("$[0].member_count").value(3))
           .andExpect(jsonPath("$[0].budget_used_micro_cents").isNumber())
           .andExpect(jsonPath("$[0].owners").isArray());
    }

    @Test
    void listMyTeams_returns_teams_for_app_admin() throws Exception {
        when(jwtDecoder.decode("admin-key-1")).thenReturn(TestJwt.adminJwt());
        mvc.perform(get("/teams/mine").header("logos-key", "admin-key-1"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray());
    }

    @Test
    void listMyTeams_requires_authentication() throws Exception {
        mvc.perform(get("/teams/mine"))
           .andExpect(status().isUnauthorized());
    }

    // ── Keycloak group link ──────────────────────────────────────────────
    // Linking a team to a Keycloak group decides who ends up in which team, so
    // it is logos_admin only: a team owner must not be able to pull an
    // arbitrary group into the team they own.

}
