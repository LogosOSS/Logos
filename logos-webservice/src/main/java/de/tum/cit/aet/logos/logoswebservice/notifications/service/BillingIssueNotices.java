package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;

import org.springframework.context.ApplicationEventPublisher;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.realtime.NotificationEvent;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRepository;

/** Deliver grouped accounting issues through the existing Logos administrator inbox. */
@Service
public class BillingIssueNotices {
    private final JdbcTemplate jdbc;
    private final NotificationService notifications;
    private final NotificationRepository repository;
    private final NotificationMapper mapper;
    private final ApplicationEventPublisher events;

    public BillingIssueNotices(JdbcTemplate jdbc, NotificationService notifications, NotificationRepository repository,
                               NotificationMapper mapper, ApplicationEventPublisher events) {
        this.jdbc = jdbc;
        this.notifications = notifications;
        this.repository = repository;
        this.mapper = mapper;
        this.events = events;
    }

    /** Claim the oldest pending rows regardless of age, including batches settled after the hour closed. */
    @Transactional
    @Scheduled(scheduler = "billingNoticeScheduler", initialDelay = 60000, fixedDelay = 10000)
    public void publishPending() {
        if (!Boolean.TRUE.equals(jdbc.queryForObject(
                "SELECT pg_try_advisory_xact_lock(hashtextextended('logos.billing_notices', 0))", Boolean.class))) return;
        closeResolvedNotices();
        var groups = jdbc.query("""
            WITH pending AS MATERIALIZED (
                SELECT id, classification_statistics #>> '{billing,issue}' AS billing_issue,
                       classification_statistics #> '{billing,image_tool}' AS image_tool,
                       model_id, model_name, provider_id, timestamp_response, settled_cost_micro_cents
                FROM log_entry
                WHERE classification_statistics #>> '{billing,issue}' IS NOT NULL
                  AND classification_statistics #>> '{billing,notice_id}' IS NULL AND result_status = 'success'
                  AND timestamp_response IS NOT NULL
                ORDER BY timestamp_response, id LIMIT 1000 FOR NO KEY UPDATE SKIP LOCKED
            )
            SELECT billing_issue, COALESCE(NULLIF(l.model_name, ''), m.name, 'Unknown model') AS model_name,
                   CASE WHEN l.image_tool IS NOT NULL THEN COALESCE(im.name, 'Unknown image model') END AS image_model,
                   l.provider_id, COALESCE(p.name, 'Unknown provider') AS provider_name,
                   date_trunc('hour', l.timestamp_response, 'UTC') AS window_start, array_agg(l.id) AS ids,
                   COALESCE(sum(l.settled_cost_micro_cents), 0) AS amount,
                   CASE WHEN count(DISTINCT m.id) = 1 THEN min(m.id) END AS model_id,
                   CASE WHEN count(DISTINCT im.id) = 1 THEN min(im.id) END AS image_model_id
            FROM pending l LEFT JOIN models m ON m.id = l.model_id LEFT JOIN providers p ON p.id = l.provider_id
            LEFT JOIN models im ON im.id = CASE WHEN pg_input_is_valid(l.image_tool->>'model_id', 'integer')
                                               THEN (l.image_tool->>'model_id')::integer END
            GROUP BY 1, 2, 3, 4, 5, 6
            """, (rs, row) -> new Group(rs.getString("billing_issue"), rs.getString("model_name"),
                rs.getString("image_model"), rs.getObject("provider_id", Integer.class), rs.getString("provider_name"),
                rs.getTimestamp("window_start").toInstant(), List.of((Integer[]) rs.getArray("ids").getArray()),
                rs.getBigDecimal("amount"), rs.getObject("model_id", Integer.class),
                rs.getObject("image_model_id", Integer.class)));
        for (Group group : groups) publish(group);
    }

    private void closeResolvedNotices() {
        var closed = repository.findClosedBillingIncidents();
        for (var notice : closed) {
            notice.closeBillingIncident();
            events.publishEvent(new NotificationEvent(notice.getId(), mapper.toWire(mapper.toDto(notice, true))));
        }
        if (!closed.isEmpty()) repository.flush();
    }

    private record Group(String reason, String model, String imageModel, Integer providerId, String provider, Instant window,
                         List<Integer> ids, BigDecimal amount, Integer modelId, Integer imageModelId) {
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
        String title = unknown ? "No charge could be calculated" : "Estimated charge booked";
        String requests = count + (count == 1 ? " request" : " requests");
        String body = unknown ? "Cost unavailable for " + requests + "."
            : "$" + amount.movePointLeft(8).stripTrailingZeros().toPlainString() + " estimated for " + requests + ".";
        long noticeId;
        if (previous.isPresent()) {
            noticeId = previous.get().id();
            // Keep the original creation time and read state as the same incident grows.
            jdbc.update("""
                UPDATE notifications SET title = ?, body = ?,
                    payload = payload || jsonb_strip_nulls(jsonb_build_object(
                        'request_count', ?::bigint, 'fallback_micro_cents', ?::numeric, 'provider', ?::text,
                        'model_id', ?::integer, 'image_model_id', ?::integer))
                WHERE id = ?
                """, title, body, count, unknown ? null : amount, group.provider(), group.modelId(), group.imageModelId(), noticeId);
        } else {
            var payload = new LinkedHashMap<String, Object>(Map.of(
                "model", group.model(), "provider", group.provider(), "reason", group.reason(), "request_count", count,
                "window_start", group.window().toString(), "window_end", end.toString()));
            if (group.modelId() != null) payload.put("model_id", group.modelId());
            if (group.imageModelId() != null) payload.put("image_model_id", group.imageModelId());
            if (group.imageModel() != null) payload.put("image_model", group.imageModel());
            if (!unknown) payload.put("fallback_micro_cents", amount);
            var request = new PublishNotificationRequestDTO(
                (unknown ? NotificationType.cloud_billing_unknown : NotificationType.cloud_billing_fallback).name(),
                title, body, payload, "webservice", null,
                List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN)));
            noticeId = notifications.publishOnce(request, eventKey);
        }
        jdbc.update(connection -> {
            var statement = connection.prepareStatement("""
                UPDATE log_entry SET classification_statistics = logos_merge_billing_metadata(
                    classification_statistics, jsonb_build_object('notice_id', ?::bigint))
                WHERE id = ANY (?)
                """);
            statement.setLong(1, noticeId);
            statement.setArray(2, connection.createArrayOf("integer", group.ids().toArray()));
            return statement;
        });
    }
}
