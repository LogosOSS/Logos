package de.tum.cit.aet.logos.logoswebservice.configuration;

import java.util.Map;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.http.ResponseEntity;
import org.springframework.http.converter.json.JacksonJsonHttpMessageConverter;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.setup.MockMvcBuilders;

import com.fasterxml.jackson.databind.ObjectMapper;
import tools.jackson.databind.PropertyNamingStrategies;
import tools.jackson.databind.json.JsonMapper;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.configuration.controller.ProviderController;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.LaneLockService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.ModelCapabilitiesUpdaterService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.PriceUpdaterService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.ProviderService;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorModelSyncClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorWorkerAdminClient;

import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.when;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

/** HTTP mappings and JSON binding; role enforcement is covered by ProviderControllerTest. */
class ProviderMaintenanceRoutesTest {

    private MockMvc mvc;
    private OrchestratorWorkerAdminClient workerAdminClient;
    private LaneLockService laneLockService;

    @BeforeEach
    void setUp() {
        workerAdminClient = mock(OrchestratorWorkerAdminClient.class);
        laneLockService = mock(LaneLockService.class);
        var controller = new ProviderController(
            mock(ProviderService.class), mock(PriceUpdaterService.class),
            mock(ModelCapabilitiesUpdaterService.class), mock(ModelRepository.class),
            workerAdminClient, mock(OrchestratorModelSyncClient.class), new ObjectMapper(),
            laneLockService, mock(AuditLogService.class));
        var json = JsonMapper.builder().propertyNamingStrategy(PropertyNamingStrategies.SNAKE_CASE).build();
        mvc = MockMvcBuilders.standaloneSetup(controller)
            .setMessageConverters(new JacksonJsonHttpMessageConverter(json))
            .build();
    }

    @Test
    void previewsSizingOnlyForTheRequestedModel() throws Exception {
        when(workerAdminClient.nodeConfigInsights(12, "org/model"))
            .thenReturn(ResponseEntity.ok(Map.of("models", java.util.List.of())));
        mvc.perform(post("/logosdb/node_config/insights")
                .param("laneModel", "org/model")
                .contentType("application/json")
                .content("""
                    {"provider_id":12}
                    """))
            .andExpect(status().isOk());
        verify(workerAdminClient).nodeConfigInsights(12, "org/model");
    }

    @ParameterizedTest
    @ValueSource(booleans = {true, false})
    void manualUnloadReleasesOnlyTheOriginalLaneLockOnConfirmation(boolean confirmed) throws Exception {
        when(laneLockService.lockedRevision(12, "lane-1")).thenReturn(42L);
        when(workerAdminClient.deleteLane(12, "lane-1")).thenReturn(confirmed
            ? ResponseEntity.ok(Map.of("ok", true))
            : ResponseEntity.status(502).body(Map.of("error", "Worker refused")));
        mvc.perform(post("/logosdb/providers/logosnode/lanes/delete")
                .contentType("application/json")
                .content("""
                    {"provider_id":12,"lane_id":"lane-1"}
                    """))
            .andExpect(status().is(confirmed ? 200 : 502));
        if (confirmed) {
            verify(laneLockService).unlockIfUnchanged(12, "lane-1", 42L);
        } else {
            verify(laneLockService, never()).unlockIfUnchanged(12, "lane-1", 42L);
        }
        verify(laneLockService, never()).unlock(12, LaneLockService.WORKER_LANE_ID);
    }

    @ParameterizedTest
    @ValueSource(strings = {"/logosdb/maintenance", "/logosdb/providers/logosnode/maintenance"})
    void statusReturnsTheOrchestratorView(String path) throws Exception {
        when(workerAdminClient.maintenanceStatus())
            .thenReturn(ResponseEntity.ok(Map.of("free", true, "limit", 1)));

        mvc.perform(get(path))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.free").value(true))
            .andExpect(jsonPath("$.limit").value(1));
        verify(workerAdminClient).maintenanceStatus();
    }

    @ParameterizedTest
    @ValueSource(strings = {"/logosdb/maintenance", "/logosdb/providers/logosnode/maintenance"})
    void calibrationReleaseForwardsTheClaim(String path) throws Exception {
        when(workerAdminClient.releaseCalibrationClaim(12, "claim-1"))
            .thenReturn(ResponseEntity.ok(Map.of("released", true, "forced", false)));

        mvc.perform(post(path + "/release_calibration")
                .contentType("application/json")
                .content("{\"provider_id\":12,\"claim_token\":\"claim-1\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.released").value(true));
        verify(workerAdminClient).releaseCalibrationClaim(12, "claim-1");
    }

    @ParameterizedTest
    @ValueSource(strings = {"/logosdb/maintenance", "/logosdb/providers/logosnode/maintenance"})
    void laneRestoreRetryAndDismissForwardTheLane(String path) throws Exception {
        when(workerAdminClient.retryLaneRestore(12, "lane-a"))
            .thenReturn(ResponseEntity.ok(Map.of("retrying", true)));
        when(workerAdminClient.dismissLaneRestore(12, "lane-a"))
            .thenReturn(ResponseEntity.ok(Map.of("dismissed", true)));

        mvc.perform(post(path + "/lane_restore/retry")
                .contentType("application/json")
                .content("{\"provider_id\":12,\"lane_id\":\"lane-a\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.retrying").value(true));
        mvc.perform(post(path + "/lane_restore/dismiss")
                .contentType("application/json")
                .content("{\"provider_id\":12,\"lane_id\":\"lane-a\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.dismissed").value(true));
        verify(workerAdminClient).retryLaneRestore(12, "lane-a");
        verify(workerAdminClient).dismissLaneRestore(12, "lane-a");
    }

    @Test
    void laneRestoreNeedsProviderAndLane() throws Exception {
        mvc.perform(post("/logosdb/maintenance/lane_restore/retry")
                .contentType("application/json").content("{\"provider_id\":12}"))
            .andExpect(status().isBadRequest())
            .andExpect(jsonPath("$.error").value("provider_id and lane_id are required"));
    }

    @ParameterizedTest
    @ValueSource(strings = {"/logosdb/maintenance", "/logosdb/providers/logosnode/maintenance"})
    void recoveryReleaseForwardsTheDeploymentAndForce(String path) throws Exception {
        when(workerAdminClient.releaseRecovery(31, true))
            .thenReturn(ResponseEntity.ok(Map.of("released", true, "forced", true)));

        mvc.perform(post(path + "/release_recovery")
                .contentType("application/json")
                .content("{\"model_provider_id\":31,\"force\":true}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.forced").value(true));
        verify(workerAdminClient).releaseRecovery(31, true);
    }
    @Test
    void nodeReleaseForwardsTheSelectedDeployment() throws Exception {
        when(workerAdminClient.releaseNodeMaintenance(12, "deploy-1"))
            .thenReturn(ResponseEntity.ok(Map.of("released", true)));
        mvc.perform(post("/logosdb/maintenance/release_node")
                .contentType("application/json")
                .content("{\"provider_id\":12,\"deployment_id\":\"deploy-1\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.released").value(true));
        verify(workerAdminClient).releaseNodeMaintenance(12, "deploy-1");
    }

    @ParameterizedTest
    @ValueSource(strings = {"{}", "{\"provider_id\":12}", "{\"provider_id\":12,\"deployment_id\":\"bad tag\"}"})
    void nodeReleaseRequiresAValidIdentity(String body) throws Exception {
        mvc.perform(post("/logosdb/maintenance/release_node").contentType("application/json").content(body))
            .andExpect(status().isBadRequest());
        org.mockito.Mockito.verifyNoInteractions(workerAdminClient);
    }
}
