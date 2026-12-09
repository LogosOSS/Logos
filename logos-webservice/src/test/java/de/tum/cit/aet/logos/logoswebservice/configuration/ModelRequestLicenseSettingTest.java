package de.tum.cit.aet.logos.logoswebservice.configuration;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.mockito.ArgumentMatchers;
import org.mockito.Mockito;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;

import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import static org.assertj.core.api.Assertions.assertThat;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfLicenseClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfReachabilityClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfReachabilityClient.HfReachabilityResult;

/**
 * The model-request endpoints with the REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL
 * environment variable set to false: the Logos admin no longer handles the
 * license of a non-gated model — the listing reports the setting (so the
 * user interface can offer the text read-only), and recording an acceptance
 * for such a model is refused. Gated models keep their handling.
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
    "REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL=false"
})
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-configuration.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(statements = {
    "DELETE FROM notifications WHERE type = 'gated_model_requested' AND payload->>'model' IN (SELECT name FROM requested_models)",
    "DELETE FROM notifications WHERE type IN ('model_license_review', 'team_model_license_review')",
    "DELETE FROM requested_models"
}, executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class ModelRequestLicenseSettingTest {

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @MockitoBean OrchestratorHfReachabilityClient hfReachabilityClient;
    @MockitoBean OrchestratorHfLicenseClient hfLicenseClient;

    @BeforeEach
    void stubHfClients() {
        // The precheck answers "still gated": the scheduled recheck runs from
        // context startup (initial delay 0) and can land on a seeded row while
        // a test runs — a reachable answer would unflag it and record an
        // acceptance out from under the test, a gated one leaves it alone.
        Mockito.lenient().when(hfReachabilityClient.check(ArgumentMatchers.anyString()))
            .thenReturn(new HfReachabilityResult(
                HfReachabilityResult.STATUS_REJECTED, HfReachabilityResult.REASON_MODEL_GATED, null));
    }

    @Test
    void list_reportsTheDisabledSetting() throws Exception {
        mvc.perform(post("/logosdb/get_model_requests")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.models").isArray())
           .andExpect(jsonPath("$.require_admin_license_approval").value(false));
    }

    @Test
    void vote_nonGatedGoesStraightToTheTeamWithoutTheLogosAdmin() throws Exception {
        Mockito.when(hfReachabilityClient.check("acme/flag-false"))
            .thenReturn(new HfReachabilityResult(HfReachabilityResult.STATUS_REACHABLE, null, null));
        Mockito.when(hfLicenseClient.fetch("acme/flag-false"))
            .thenReturn(new OrchestratorHfLicenseClient.HfLicenseResult(
                "apache-2.0", "LICENSE.md", "License text of acme/flag-false", null, null, null));

        mvc.perform(post("/logosdb/add_model_request")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"name\": \"acme/flag-false\", \"team_id\": 2001}"))
           .andExpect(status().isOk());

        // The Logos admin is skipped entirely while the setting is off.
        assertThat(jdbc.queryForObject(
            "SELECT COUNT(*) FROM notifications WHERE type = 'model_license_review' "
                + "AND payload->>'model' = 'acme/flag-false'", Integer.class)).isZero();
        // The review notice goes straight to the team's two owners.
        Integer ownerTargets = jdbc.queryForObject(
            "SELECT COUNT(*) FROM notification_recipients r JOIN notifications n ON n.id = r.notification_id "
                + "WHERE n.type = 'team_model_license_review' AND n.payload->>'model' = 'acme/flag-false' "
                + "AND r.recipient_kind = 'user'", Integer.class);
        assertThat(ownerTargets).isEqualTo(2);
    }

    @Test
    void withdrawingTheLastVoteResolvesTheTeamLicenseReview() throws Exception {
        Mockito.when(hfReachabilityClient.check("acme/undo-team"))
            .thenReturn(new HfReachabilityResult(HfReachabilityResult.STATUS_REACHABLE, null, null));
        Mockito.when(hfLicenseClient.fetch("acme/undo-team"))
            .thenReturn(new OrchestratorHfLicenseClient.HfLicenseResult(
                "apache-2.0", "LICENSE.md", "License text of acme/undo-team", null, null, null));
        mvc.perform(post("/logosdb/add_model_request")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"name\": \"acme/undo-team\", \"team_id\": 2001}"))
           .andExpect(status().isOk());
        Long reviewId = jdbc.queryForObject(
            "SELECT id FROM notifications WHERE type = 'team_model_license_review' "
                + "AND payload->>'model' = 'acme/undo-team'", Long.class);

        mvc.perform(post("/logosdb/remove_model_request")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"name\": \"acme/undo-team\"}"))
           .andExpect(status().isOk());

        assertThat(jdbc.queryForObject(
            "SELECT COUNT(*) FROM requested_models WHERE name = 'acme/undo-team'", Integer.class)).isZero();
        assertThat(jdbc.queryForObject(
            "SELECT resolved FROM notifications WHERE id = ?", Boolean.class, reviewId)).isTrue();
    }

    @Test
    void approveLicense_isRefusedForANonGatedModel() throws Exception {
        int id = seedModelWithLicense("acme/licensed", "apache-2.0", false);

        mvc.perform(post("/logosdb/approve_model_license")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_id\": " + id + "}"))
           .andExpect(status().isBadRequest());

        // The refusal comes before any write: nothing was recorded.
        assertThat(jdbc.queryForObject(
            "SELECT COUNT(*) FROM model_license_approvals WHERE requested_model_id = ?",
            Integer.class, id)).isZero();
    }

    @Test
    void approveLicense_stillRecordsTheAcceptanceForAGatedModel() throws Exception {
        // The setting exempts non-gated models only; a gated row keeps its
        // acceptance handling.
        int id = seedModelWithLicense("acme/gated-licensed", "llama3", true);

        mvc.perform(post("/logosdb/approve_model_license")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_id\": " + id + "}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.approved").value(true))
           .andExpect(jsonPath("$.approved_at").isNotEmpty());
    }

    @Test
    void teamApprove_recordsTheAcceptanceWithoutTheLogosAdmin() throws Exception {
        // While the setting is false the team's acceptance is the only one:
        // no global row is required — and none is created by accepting.
        int id = seedTeamModelWithLicense("acme/team-only", "apache-2.0");

        mvc.perform(post("/logosdb/approve_team_model_license")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"team_id\": 2001, \"model_id\": " + id + "}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.approved").value(true))
           .andExpect(jsonPath("$.admin_approved").value(false));

        assertThat(jdbc.queryForObject(
            "SELECT COUNT(*) FROM model_license_approvals WHERE requested_model_id = ? AND team_id = 2001",
            Integer.class, id)).isEqualTo(1);
        assertThat(jdbc.queryForObject(
            "SELECT COUNT(*) FROM model_license_approvals WHERE requested_model_id = ? AND team_id IS NULL",
            Integer.class, id)).isZero();
    }

    @Test
    void teamList_reportsTheDisabledSetting() throws Exception {
        seedTeamModelWithLicense("acme/team-reference", "apache-2.0");

        mvc.perform(post("/logosdb/get_team_model_requests")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"team_id\": 2001}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.models").isArray())
           .andExpect(jsonPath("$.models.length()").value(1))
           .andExpect(jsonPath("$.require_admin_license_approval").value(false));
    }

    @Test
    void list_keepsReportingTheLicenseStateOfANonGatedModel() throws Exception {
        // The setting changes who handles the license, not what the listing
        // reports: the row's license state is unchanged.
        int id = seedModelWithLicense("acme/reference-only", "apache-2.0", false);

        mvc.perform(post("/logosdb/get_model_requests")
                .with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.models[?(@.id == " + id + ")].license_status").value("available"))
           .andExpect(jsonPath("$.models[?(@.id == " + id + ")].license_approved").value(false));
    }

    private int seedModelWithLicense(String name, String licenseId, boolean gated) {
        jdbc.update("INSERT INTO requested_models (name, is_gated, license_id, license_text, license_fetched_date) "
            + "VALUES (?, ?, ?, ?, now())",
            name, gated, licenseId, licenseId == null ? null : "License text of " + name);
        return jdbc.queryForObject("SELECT id FROM requested_models WHERE name = ?", Integer.class, name);
    }

    /** A non-gated row with a license, first requested by team 2001. */
    private int seedTeamModelWithLicense(String name, String licenseId) {
        jdbc.update("INSERT INTO requested_models "
                + "(name, is_gated, first_requesting_team, license_id, license_text, license_fetched_date) "
                + "VALUES (?, false, 2001, ?, ?, now())",
            name, licenseId, licenseId == null ? null : "License text of " + name);
        return jdbc.queryForObject("SELECT id FROM requested_models WHERE name = ?", Integer.class, name);
    }
}
