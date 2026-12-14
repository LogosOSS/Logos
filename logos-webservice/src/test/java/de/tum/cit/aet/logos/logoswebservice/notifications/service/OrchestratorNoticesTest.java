package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import static org.assertj.core.api.Assertions.assertThat;

import java.util.List;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.annotation.Import;
import org.springframework.data.domain.PageRequest;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.transaction.annotation.Propagation;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.support.TransactionTemplate;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationResponseDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRepository;

@SpringBootTest
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.orchestrator.url=",
    "logos.orchestrator.internal-secret="
})
@Transactional
class OrchestratorNoticesTest {
    @Autowired JdbcTemplate jdbc;
    @Autowired OrchestratorNotices notices;
    @Autowired NotificationRepository repository;
    @Autowired NotificationService inbox;
    @Autowired TransactionTemplate transaction;
    @MockitoBean JwtDecoder jwtDecoder;

    @Test
    void aReplayedBenchmarkKeepsTheOriginalNotificationAndAudience() {
        jdbc.update("""
            INSERT INTO benchmark_completion_events(event_id, payload) VALUES ('nightly:31:2026-10-28',
                '{"provider_name":"node-a","benchmark_id":12,"status":"completed","successful_configurations":2,
                  "title":"spoofed","targets":[{"kind":"user","id":9}]}')
            """);
        notices.publishBenchmarks();
        var original = repository.findByEventKey("orchestrator:nightly:31:2026-10-28").orElseThrow();
        assertThat(original.getType()).isEqualTo(NotificationType.benchmark_result_ready);
        assertThat(original.getTitle()).isEqualTo("Nightly benchmark finished");
        assertThat(original.getBody()).contains("Benchmark #12.");
        assertThat(original.getPayload()).contains("\"benchmark_id\"");
        assertThat(jdbc.update("UPDATE benchmark_completion_events SET delivered_at = NULL WHERE delivered_at IS NOT NULL"))
            .isEqualTo(1);
        notices.publishBenchmarks();
        notices.publishBenchmarks();
        assertThat(jdbc.queryForObject("SELECT delivered_at IS NOT NULL FROM benchmark_completion_events", Boolean.class)).isTrue();
        assertThat(inbox.listMine(8, "logos_admin", List.of(), false, PageRequest.of(0, 50)).getContent())
            .extracting(NotificationResponseDTO::id).containsExactly(original.getId());
        assertThat(inbox.unreadCount(9, "app_developer", List.of())).isZero();
    }

    private void report(int provider) {
        jdbc.update("""
            INSERT INTO node_deployment_reports(provider_id, deployment_id, node, tag, outcome, message,
                                                requested_by, sole_replica_models)
            VALUES (?, 'd1', 'node-a', 'v2', 'rolled_back', 'Check failed. More details.', '/runs/42', '{}')
            """, provider);
    }

    @Test
    @Transactional(propagation = Propagation.NOT_SUPPORTED)
    void rollbackLeavesNoInboxItem() {
        transaction.executeWithoutResult(status -> {
            report(42);
            notices.publishNodeReports();
            assertThat(repository.findByEventKey("orchestrator:deployment:42:d1")).isPresent();
            status.setRollbackOnly();
        });
        assertThat(repository.findByEventKey("orchestrator:deployment:42:d1")).isEmpty();
    }

    @Test
    void nodeRetriesAfterCommitAreIdempotentAndScopedToTheAuthenticatedProvider() {
        report(31);
        notices.publishNodeReports();
        report(31);
        report(32);
        notices.publishNodeReports();
        assertThat(repository.count()).isEqualTo(2);
        var notice = repository.findByEventKey("orchestrator:deployment:31:d1").orElseThrow();
        assertThat(notice.getType()).isEqualTo(NotificationType.deployment_failed);
        assertThat(notice.getTitle()).isEqualTo("node-a was rolled back after deploying v2");
        assertThat(notice.getBody()).isEqualTo("Check failed.\nrun 42");
        assertThat(notice.getPayload()).contains("More details.").doesNotContain("reported_at", "shared_key");
        assertThat(repository.findByEventKey("orchestrator:deployment:32:d1")).isPresent();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM node_deployment_reports", Integer.class)).isZero();
    }
}
