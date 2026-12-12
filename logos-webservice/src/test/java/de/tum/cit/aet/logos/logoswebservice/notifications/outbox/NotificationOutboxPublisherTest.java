package de.tum.cit.aet.logos.logoswebservice.notifications.outbox;

import static org.assertj.core.api.Assertions.assertThat;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRecipientRepository;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRepository;

/**
 * The outbox the orchestrator writes into: this service publishes the pending
 * rows, once each. Exercises the publisher against a real database, so the
 * event-key deduplication and the fan-out are the ones production uses.
 */
@SpringBootTest
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.auth.roles.logos-admin=itg-admin",
    "logos.auth.roles.app-admin=chair-member",
    "logos.auth.sync-debounce-minutes=5",
    "logos.orchestrator.url=",
    "logos.notifications.outbox-interval-ms=3600000"
})
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-notifications.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-notifications.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class NotificationOutboxPublisherTest {

    @Autowired JdbcTemplate jdbc;
    @Autowired NotificationOutboxPublisher publisher;
    @Autowired NotificationRepository notifications;
    @Autowired NotificationRecipientRepository recipients;
    @MockitoBean JwtDecoder jwtDecoder;

    private void queue(String eventKey, String type, String title) {
        jdbc.update("""
            INSERT INTO notification_outbox(event_key, notification_type, title, body, payload, targets)
            VALUES (?, ?, ?, 'the body', '{"node": "worker-a"}'::jsonb, '[{"kind": "role", "role": "logos_admin"}]'::jsonb)
            """, eventKey, type, title);
    }

    private long publishedCount() {
        return jdbc.queryForObject("SELECT COUNT(*) FROM notification_outbox WHERE published_at IS NOT NULL",
            Long.class);
    }

    @Test
    void aQueuedNoticeBecomesOneNotificationAndLeavesTheOutbox() {
        queue("deployment:31:d1", "deployment", "worker-a now runs v2");

        publisher.publishPending();

        var deployment = notifications.findAll().stream()
            .filter(n -> n.getType() == NotificationType.deployment)
            .toList();
        assertThat(deployment).hasSize(1);
        // The orchestrator is the producer even though no request came from it.
        assertThat(deployment.get(0).getSource()).isEqualTo("orchestrator");
        assertThat(deployment.get(0).getTitle()).isEqualTo("worker-a now runs v2");
        assertThat(deployment.get(0).getEventKey()).isEqualTo("orchestrator:deployment:31:d1");
        assertThat(recipients.findAll().stream()
            .filter(r -> r.getNotificationId().equals(deployment.get(0).getId()))
            .toList()).singleElement().extracting(r -> r.getRecipientRole()).isEqualTo("logos_admin");
        assertThat(publishedCount()).isEqualTo(1L);
    }

    @Test
    void retryingTheSameEventKeyCreatesOnlyOneNotification() {
        queue("nightly:31:2026-10-28", "benchmark_result_ready", "Nightly benchmark finished");
        // A producer that wrote the row twice: the unique index stops the second.
        jdbc.update("""
            INSERT INTO notification_outbox(event_key, notification_type, title, targets)
            VALUES ('nightly:31:2026-10-28', 'benchmark_result_ready', 'Nightly benchmark finished',
                    '[{"kind": "role", "role": "logos_admin"}]'::jsonb)
            ON CONFLICT (event_key) DO NOTHING
            """);

        publisher.publishPending();
        publisher.publishPending();

        assertThat(notifications.count()).isEqualTo(5L);
        assertThat(publishedCount()).isEqualTo(1L);
    }

    @Test
    void aNoticeThisServiceRefusesIsDroppedInsteadOfRetried() {
        queue("bad:1", "no_such_type", "Unknown");

        publisher.publishPending();

        // One warning and no inbox item; the row must not block the ones behind it.
        assertThat(notifications.count()).isEqualTo(4L);
        assertThat(publishedCount()).isEqualTo(1L);
    }
}
