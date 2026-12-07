package de.tum.cit.aet.logos.logoswebservice.orchestrator;

import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Qualifier;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.http.HttpEntity;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpMethod;
import org.springframework.http.ResponseEntity;
import org.springframework.stereotype.Service;
import org.springframework.web.client.HttpClientErrorException;
import org.springframework.web.client.HttpServerErrorException;
import org.springframework.web.client.RestTemplate;

@Service
public class OrchestratorWorkerAdminClient {

    private static final Logger log = LoggerFactory.getLogger(OrchestratorWorkerAdminClient.class);

    private final RestTemplate restTemplate;

    @Value("${logos.orchestrator.url:}")
    private String orchestratorUrl;

    @Value("${logos.orchestrator.internal-secret:}")
    private String internalSecret;

    public OrchestratorWorkerAdminClient(@Qualifier("workerAdminRestTemplate") RestTemplate restTemplate) {
        this.restTemplate = restTemplate;
    }

    /** Calibrates the models of a node that need it; with a model name, only that one. */
    public ResponseEntity<Map> calibrateUncalibrated(int providerId, String model) {
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("provider_id", providerId);
        if (model != null && !model.isBlank()) {
            body.put("model", model);
        }
        return post("/internal/logosnode/calibrate_uncalibrated", body);
    }

    /** Drops the unsupported verdict of one model on a node and calibrates the model again. */
    public ResponseEntity<Map> retryCalibration(int providerId, String model) {
        return post("/internal/logosnode/retry_calibration", Map.of("provider_id", providerId, "model", model));
    }

    /** The models a node is configured with and the revision of that list. */
    public ResponseEntity<Map> getNodeConfig(int providerId) {
        return post("/internal/logosnode/node_config/get", Map.of("provider_id", providerId));
    }

    /**
     * Replaces the whole model list of a node. userId is the administrator the
     * token belongs to; null stores no author.
     */
    public ResponseEntity<Map> replaceNodeConfig(int providerId, Integer userId, int expectedRevision,
                                                 List<Map<String, Object>> entries) {
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("provider_id", providerId);
        if (userId != null) {
            body.put("user_id", userId);
        }
        body.put("expected_revision", expectedRevision);
        body.put("entries", entries);
        return post("/internal/logosnode/node_config/replace", body);
    }

    /** Measured and benchmarked values next to the models of a node. */
    public ResponseEntity<Map> nodeConfigInsights(int providerId) {
        return post("/internal/logosnode/node_config/insights", Map.of("provider_id", providerId));
    }

    public ResponseEntity<Map> nodeConfigInsights(int providerId, String laneModel) {
        return post("/internal/logosnode/node_config/insights", Map.of("provider_id", providerId, "lane_model", laneModel));
    }

    /** The node-wide settings of a node and the revision of that document. */
    public ResponseEntity<Map> getNodeSettings(int providerId) {
        return post("/internal/logosnode/node_settings/get", Map.of("provider_id", providerId));
    }

    /**
     * Replaces the node-wide settings of a node. userId is the administrator the
     * token belongs to; null stores no author.
     */
    public ResponseEntity<Map> replaceNodeSettings(int providerId, Integer userId, int expectedRevision,
                                                   Map<String, Object> settings) {
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("provider_id", providerId);
        if (userId != null) {
            body.put("user_id", userId);
        }
        body.put("expected_revision", expectedRevision);
        body.put("settings", settings);
        return post("/internal/logosnode/node_settings/replace", body);
    }

    public ResponseEntity<Map> stopCalibration(int providerId) {
        return post("/internal/logosnode/stop_calibration", Map.of("provider_id", providerId));
    }

    /** What holds the cluster-wide maintenance slot: calibrations, benchmarks and nightly recoveries. */
    public ResponseEntity<Map> maintenanceStatus() {
        return get("/internal/maintenance/status");
    }

    /**
     * Releases one calibration claim. The orchestrator stops the calibration
     * first and keeps the claim while the worker still reports a session.
     */
    public ResponseEntity<Map> releaseCalibrationClaim(int providerId, String claimToken) {
        return post("/internal/maintenance/calibration/release",
            Map.of("provider_id", providerId, "claim_token", claimToken));
    }

    /**
     * Releases a nightly recovery journal. Without force the orchestrator
     * first checks that the worker runs the lane's original settings.
     */
    public ResponseEntity<Map> releaseRecovery(int modelProviderId, boolean force) {
        return post("/internal/maintenance/recovery/release",
            Map.of("model_provider_id", modelProviderId, "force", force));
    }

    /** Tries a lane again that a calibration stopped. */
    public ResponseEntity<Map> retryLaneRestore(int providerId, String laneId) {
        return post("/internal/maintenance/lane-restore/retry",
            Map.of("provider_id", providerId, "lane_id", laneId));
    }

    /** Stops restoring a lane that a calibration stopped. */
    public ResponseEntity<Map> dismissLaneRestore(int providerId, String laneId) {
        return post("/internal/maintenance/lane-restore/dismiss",
            Map.of("provider_id", providerId, "lane_id", laneId));
    }

    /** Revoke the node lease selected by an administrator. */
    public ResponseEntity<Map> releaseNodeMaintenance(int providerId, String deploymentId) {
        return post("/internal/maintenance/node/release",
            Map.of("provider_id", providerId, "deployment_id", deploymentId));
    }

    public ResponseEntity<Map> deleteLane(int providerId, String laneId) {
        return post("/internal/logosnode/lanes/delete", Map.of("provider_id", providerId, "lane_id", laneId));
    }

    public ResponseEntity<Map> sleepLane(int providerId, String laneId) {
        return post("/internal/logosnode/lanes/sleep", Map.of("provider_id", providerId, "lane_id", laneId));
    }

    public ResponseEntity<Map> wakeLane(int providerId, String laneId) {
        return post("/internal/logosnode/lanes/wake", Map.of("provider_id", providerId, "lane_id", laneId));
    }

    /**
     * Takes a busy lane offline without dropping its in-flight requests: the
     * orchestrator marks the lane out of the rotation, waits for the in-flight
     * requests to finish, and only then sleeps the lane (or unloads it when
     * the host cannot hold a resident sleeper). The wait plus the sleep
     * command stay under this client's read timeout, so a plain post is
     * enough.
     */
    public ResponseEntity<Map> drainLane(int providerId, String laneId) {
        return post("/internal/logosnode/lanes/drain", Map.of("provider_id", providerId, "lane_id", laneId));
    }

    /**
     * Requests a lane load. The orchestrator only accepts the request and loads
     * in the background — a model can take minutes — so this returns as quickly
     * as any other admin call and this client's read timeout is enough.
     */
    public ResponseEntity<Map> addLane(int providerId, Map<String, Object> lane) {
        return post("/internal/logosnode/lanes/add", Map.of("provider_id", providerId, "lane", lane));
    }

    /**
     * Asks the orchestrator for the outcome of the most recent manual load of a
     * model. The load itself runs in the background after addLane's 202, and a
     * refusal there (e.g. not enough VRAM) is otherwise only a log line — the
     * statistics UI polls this while its "Loading" note is up.
     */
    public ResponseEntity<Map> getLaneLoadStatus(int providerId, String model) {
        return post("/internal/logosnode/lanes/load_status", Map.of("provider_id", providerId, "model", model));
    }

    public ResponseEntity<Map> startModelBenchmark(int modelProviderId, int sampleSize, int maxOutputTokens,
                                                   Map<String, Object> settings) {
        Map<String, Object> body = new LinkedHashMap<>(settings);
        body.put("model_provider_id", modelProviderId);
        body.put("samples", sampleSize);
        body.put("max_output_tokens", maxOutputTokens);
        return post("/internal/model_benchmarks/run", body);
    }

    public ResponseEntity<Map> benchmarkDatasets(String operation, Map<String, Object> body) {
        return post("/internal/model_benchmarks/datasets/" + operation, body);
    }

    public ResponseEntity<Map> nightlyBenchmark(String operation, Map<String, Object> body) {
        return post("/internal/model_benchmarks/nightly/" + operation, body);
    }

    public ResponseEntity<Map> benchmarkLimits(Map<String, Object> body) {
        return post("/internal/model_benchmarks/limits", body);
    }

    public ResponseEntity<Map> cancelModelBenchmark(int jobId) {
        return post("/internal/model_benchmarks/jobs/" + jobId + "/cancel", Map.of());
    }

    private ResponseEntity<Map> get(String path) {
        try {
            return reencodedJson(restTemplate.exchange(orchestratorUrl + path, HttpMethod.GET,
                new HttpEntity<>(headers()), Map.class));
        } catch (HttpClientErrorException | HttpServerErrorException e) {
            log.warn("Orchestrator worker admin call to {} failed: {} {}", path, e.getStatusCode(), e.getResponseBodyAsString());
            throw e;
        }
    }

    private ResponseEntity<Map> post(String path, Map<String, Object> body) {
        HttpHeaders headers = headers();
        headers.set("Content-Type", "application/json");
        try {
            return reencodedJson(restTemplate.postForEntity(
                orchestratorUrl + path,
                new HttpEntity<>(body, headers),
                Map.class
            ));
        } catch (HttpClientErrorException | HttpServerErrorException e) {
            log.warn("Orchestrator worker admin call to {} failed: {} {}", path, e.getStatusCode(), e.getResponseBodyAsString());
            throw e;
        }
    }

    private static <T> ResponseEntity<T> reencodedJson(ResponseEntity<T> upstream) {
        // MVC serializes this decoded body again, so the upstream length, encoding and
        // transfer framing must not describe the bytes sent to our caller.
        return ResponseEntity.status(upstream.getStatusCode()).body(upstream.getBody());
    }

    private HttpHeaders headers() {
        if (orchestratorUrl.isBlank() || internalSecret.isBlank()) {
            throw new IllegalStateException("Orchestrator URL or internal secret not configured");
        }
        HttpHeaders headers = new HttpHeaders();
        headers.set("Authorization", "Bearer " + internalSecret);
        return headers;
    }
}
