package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.time.temporal.ChronoUnit;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;

import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;

/** Deliver grouped accounting issues through the existing Logos administrator inbox. */
@Service
public class BillingIssueNotices {
    private static final DateTimeFormatter UTC = DateTimeFormatter.ofPattern("uuuu-MM-dd HH:mm").withZone(ZoneOffset.UTC);
    private final JdbcTemplate jdbc;
    private final NotificationService notifications;

    public BillingIssueNotices(JdbcTemplate jdbc, NotificationService notifications) {
        this.jdbc = jdbc;
        this.notifications = notifications;
    }

    /** Claim the oldest pending rows regardless of age, including batches settled after the hour closed. */
    @Transactional
    @Scheduled(scheduler = "billingNoticeScheduler", initialDelay = 60000, fixedDelay = 10000)
    public void publishPending() {
        if (!Boolean.TRUE.equals(jdbc.queryForObject(
                "SELECT pg_try_advisory_xact_lock(hashtextextended('logos.billing_notices', 0))", Boolean.class))) return;
        var groups = jdbc.query("""
            WITH pending AS MATERIALIZED (
                SELECT id, billing_issue, model_id, model_name, provider_id, timestamp_response, settled_cost_micro_cents
                FROM log_entry
                WHERE billing_issue IS NOT NULL AND billing_notice_id IS NULL AND result_status = 'success'
                  AND timestamp_response IS NOT NULL
                ORDER BY timestamp_response, id LIMIT 1000 FOR NO KEY UPDATE SKIP LOCKED
            )
            SELECT billing_issue, COALESCE(NULLIF(l.model_name, ''), m.name, 'Unknown model') AS model_name,
                   CASE WHEN iu.log_entry_id IS NOT NULL THEN COALESCE(im.name, 'Unknown image model') END AS image_model,
                   l.provider_id, COALESCE(p.name, 'Unknown provider') AS provider_name,
                   date_trunc('hour', l.timestamp_response, 'UTC') AS window_start, array_agg(l.id) AS ids,
                   COALESCE(sum(l.settled_cost_micro_cents), 0) AS amount
            FROM pending l LEFT JOIN models m ON m.id = l.model_id LEFT JOIN providers p ON p.id = l.provider_id
            LEFT JOIN log_entry_image_usage iu ON iu.log_entry_id = l.id LEFT JOIN models im ON im.id = iu.model_id
            GROUP BY 1, 2, 3, 4, 5, 6
            """, (rs, row) -> new Group(rs.getString("billing_issue"), rs.getString("model_name"),
                rs.getString("image_model"), rs.getObject("provider_id", Integer.class), rs.getString("provider_name"),
                rs.getTimestamp("window_start").toInstant(), List.of((Integer[]) rs.getArray("ids").getArray()),
                rs.getBigDecimal("amount")));
        for (Group group : groups) publish(group);
    }

    private record Group(String reason, String model, String imageModel, Integer providerId, String provider, Instant window,
                         List<Integer> ids, BigDecimal amount) {
        String eventKey() {
            // Keep the key bounded for arbitrary model names. The log retains the name after model deletion.
            String models = model + "\0" + (imageModel == null ? "" : imageModel);
            var modelKey = UUID.nameUUIDFromBytes(models.getBytes(StandardCharsets.UTF_8));
            return "billing:" + window.getEpochSecond() + ":" + providerId + ":" + modelKey + ":" + reason;
        }
    }

    private record Previous(long id, long count, BigDecimal amount) {}

    private void publish(Group group) {
        String eventKey = group.eventKey();
        var previous = jdbc.query("""
            SELECT id, (payload->>'request_count')::bigint AS n,
                   COALESCE((payload->>'fallback_micro_cents')::numeric, 0) AS amount
            FROM notifications WHERE event_key = ?
            """, (rs, row) -> new Previous(rs.getLong("id"), rs.getLong("n"), rs.getBigDecimal("amount")),
            "webservice:" + eventKey).stream().findFirst();
        long count = group.ids().size() + previous.map(Previous::count).orElse(0L);
        BigDecimal amount = group.amount().add(previous.map(Previous::amount).orElse(BigDecimal.ZERO));
        Instant end = group.window().plus(1, ChronoUnit.HOURS);
        boolean unknown = "unknown_price".equals(group.reason());
        String reason = switch (group.reason()) {
            case "fallback_missing_usage" -> "Logos did not record billable usage.";
            case "fallback_missing_price" -> "The reported usage had no complete price.";
            case "unknown_price" -> "A complete price could not be calculated from the available usage and tariffs.";
            default -> throw new IllegalStateException("Unrecognized cloud billing issue");
        };
        String models = group.imageModel() == null ? group.model() : group.model() + " with image model " + group.imageModel();
        String body = "%d successful %s for %s at %s, %s to %s UTC. %s".formatted(count,
            count == 1 ? "request" : "requests", models, group.provider(),
            UTC.format(group.window()), UTC.format(end), reason);
        if (!unknown) body += " Logos booked $" + amount.movePointLeft(8).stripTrailingZeros().toPlainString() + " as a fallback.";
        long noticeId;
        if (previous.isPresent()) {
            noticeId = previous.get().id();
            // Keep the original creation time and read state as the same incident grows.
            jdbc.update("""
                UPDATE notifications SET body = ?,
                    payload = payload || jsonb_strip_nulls(jsonb_build_object(
                        'request_count', ?::bigint, 'fallback_micro_cents', ?::numeric, 'provider', ?::text))
                WHERE id = ?
                """, body, count, unknown ? null : amount, group.provider(), noticeId);
        } else {
            var payload = new LinkedHashMap<String, Object>(Map.of(
                "model", group.model(), "provider", group.provider(), "reason", group.reason(), "request_count", count,
                "window_start", group.window().toString(), "window_end", end.toString()));
            if (group.imageModel() != null) payload.put("image_model", group.imageModel());
            if (!unknown) payload.put("fallback_micro_cents", amount);
            var request = new PublishNotificationRequestDTO(
                (unknown ? NotificationType.cloud_billing_unknown : NotificationType.cloud_billing_fallback).name(),
                unknown ? "Unknown cloud charge" : "Estimated cloud charge", body, payload, "webservice", null,
                List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN)));
            noticeId = notifications.publishOnce(request, eventKey);
        }
        jdbc.update(connection -> {
            var statement = connection.prepareStatement("UPDATE log_entry SET billing_notice_id = ? WHERE id = ANY (?)");
            statement.setLong(1, noticeId);
            statement.setArray(2, connection.createArrayOf("integer", group.ids().toArray()));
            return statement;
        });
    }
}
