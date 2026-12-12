package de.tum.cit.aet.logos.logoswebservice.notifications.outbox;

import java.util.List;
import java.util.Map;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.ObjectMapper;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationService;

/**
 * Publishes the notifications other components have queued in
 * {@code notification_outbox}.
 *
 * <p>The orchestrator does not publish notifications itself and does not call
 * this service: it records the notice it wants as a row, and this publisher
 * turns the pending rows into notifications. The database is the queue, so
 * there is no endpoint for the orchestrator to reach and no credential between
 * the two services — and a notice survives a restart of either side.
 *
 * <p>A row is published once. The event key is the deduplication key
 * ({@code NotificationService.publishOnce} locks on it), so a row written twice,
 * or two replicas reading the same row, still yields one notification. A row the
 * service refuses (an unknown type, a title over its column, no targets) is
 * marked published after one warning: it can never succeed, and retrying it
 * every interval would hide the rows behind it. Anything else — a database or
 * fan-out failure — leaves the row pending for the next pass.
 */
@Service
public class NotificationOutboxPublisher {

    private static final Logger log = LoggerFactory.getLogger(NotificationOutboxPublisher.class);
    private static final int BATCH = 20;
    private static final String SOURCE = "orchestrator";

    private final JdbcTemplate jdbc;
    private final NotificationService notifications;
    private final ObjectMapper objectMapper;

    public NotificationOutboxPublisher(JdbcTemplate jdbc, NotificationService notifications, ObjectMapper objectMapper) {
        this.jdbc = jdbc;
        this.notifications = notifications;
        this.objectMapper = objectMapper;
    }

    /** Publish the oldest queued notices. One replica at a time; the others skip the pass. */
    @Transactional
    @Scheduled(initialDelay = 5000, fixedDelayString = "${logos.notifications.outbox-interval-ms:5000}")
    public void publishPending() {
        if (!Boolean.TRUE.equals(jdbc.queryForObject(
                "SELECT pg_try_advisory_xact_lock(hashtextextended('logos.notification_outbox', 0))", Boolean.class))) {
            return;
        }
        List<Map<String, Object>> pending = jdbc.queryForList(
            "SELECT id, event_key, notification_type, title, body, payload, targets FROM notification_outbox "
                + "WHERE published_at IS NULL ORDER BY created_at, id LIMIT ? FOR NO KEY UPDATE SKIP LOCKED",
            BATCH);
        for (Map<String, Object> row : pending) {
            long id = ((Number) row.get("id")).longValue();
            try {
                notifications.publishOnce(request(row), (String) row.get("event_key"));
            } catch (IllegalArgumentException e) {
                log.warn("Dropping notification outbox row {} ({}): {}", id, row.get("event_key"), e.getMessage());
            } catch (RuntimeException e) {
                log.warn("Notification outbox row {} stays queued", id, e);
                return;
            }
            jdbc.update("UPDATE notification_outbox SET published_at = now() WHERE id = ?", id);
        }
        // A published row has done its work. A month stays for inspection; a row
        // that never publishes is still there, and it is the one to look at.
        jdbc.update("DELETE FROM notification_outbox WHERE published_at IS NOT NULL"
            + " AND published_at < now() - interval '30 days'");
    }

    private PublishNotificationRequestDTO request(Map<String, Object> row) {
        return new PublishNotificationRequestDTO(
            (String) row.get("notification_type"),
            (String) row.get("title"),
            (String) row.get("body"),
            read(row.get("payload"), new TypeReference<Map<String, Object>>() {}),
            SOURCE,
            null,
            read(row.get("targets"), new TypeReference<List<NotificationTargetDTO>>() {}));
    }

    private <T> T read(Object json, TypeReference<T> type) {
        if (json == null) {
            return null;
        }
        try {
            return objectMapper.readValue(json.toString(), type);
        } catch (JsonProcessingException e) {
            throw new IllegalArgumentException("unreadable notification outbox column: " + e.getMessage(), e);
        }
    }
}
