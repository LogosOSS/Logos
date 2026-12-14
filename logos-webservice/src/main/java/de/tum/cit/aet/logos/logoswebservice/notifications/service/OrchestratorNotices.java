package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import java.util.List;
import java.util.Map;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;

/**
 * Turn authenticated node reports and nightly results into admin notices.
 * Each transaction locks only its own rows and acknowledges them with the inbox write.
 * Preserve the original source and event keys across upgrades and node-manager retries.
 */
@Service
public class OrchestratorNotices {
    private final JdbcTemplate jdbc;
    private final ObjectMapper json;
    private final NotificationService notifications;

    public OrchestratorNotices(JdbcTemplate jdbc, ObjectMapper json, NotificationService notifications) {
        this.jdbc = jdbc;
        this.json = json;
        this.notifications = notifications;
    }

    @Scheduled(scheduler = "orchestratorNoticeScheduler", initialDelay = 15000, fixedDelay = 15000)
    @Transactional
    public void publishBenchmarks() {
        var results = jdbc.query("""
            SELECT event_id, payload FROM benchmark_completion_events
            WHERE delivered_at IS NULL AND length(event_id) BETWEEN 1 AND 180
              AND btrim(event_id) <> '' AND jsonb_typeof(payload) = 'object'
              AND payload->>'status' IS NOT NULL AND payload->>'provider_name' IS NOT NULL
            ORDER BY created_at, event_id LIMIT 20 FOR UPDATE SKIP LOCKED
            """, (rs, i) -> new Result(rs.getString("event_id"), parse(rs.getString("payload"))));
        for (var result : results) {
            var notice = new BenchmarkNotice(result.payload());
            publish(result.id(), NotificationType.benchmark_result_ready, notice.title(), notice.body(), result.payload());
            jdbc.update("UPDATE benchmark_completion_events SET delivered_at = now() WHERE event_id = ?", result.id());
        }
    }

    @Scheduled(scheduler = "orchestratorNoticeScheduler", initialDelay = 5000, fixedDelay = 5000)
    @Transactional
    public void publishNodeReports() {
        var reports = jdbc.query("""
            SELECT provider_id, to_jsonb(r) - 'reported_at' - 'provider_id' AS report
            FROM node_deployment_reports r
            ORDER BY reported_at, provider_id, deployment_id LIMIT 20 FOR UPDATE SKIP LOCKED
            """, (rs, i) -> new Report(rs.getInt("provider_id"), parse(rs.getString("report"))));
        for (var report : reports) {
            String id = report.payload().get("deployment_id").asText();
            var notice = new NodeDeploymentNotice(report.payload());
            publish("deployment:" + report.providerId() + ":" + id, notice.type(), notice.title(), notice.body(),
                report.payload());
            jdbc.update("DELETE FROM node_deployment_reports WHERE provider_id = ? AND deployment_id = ?",
                report.providerId(), id);
        }
    }

    private record Result(String id, JsonNode payload) {}
    private record Report(int providerId, JsonNode payload) {}

    private JsonNode parse(String payload) {
        try {
            return json.readTree(payload);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("Cannot read the stored result", e);
        }
    }

    private void publish(String key, NotificationType type, String title, String body, JsonNode payload) {
        Map<String, Object> facts = json.convertValue(payload, new TypeReference<>() {});
        notifications.publishOnce(new PublishNotificationRequestDTO(
            type.name(), title, body, facts, "orchestrator", null, List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN))), key);
    }
}
