package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.regex.Pattern;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.support.TransactionTemplate;
import org.springframework.web.client.RestClientException;
import org.springframework.web.client.RestTemplate;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;

/** Derive review tasks from committed calibration verdicts and model configuration. */
@Service
public class RemoteCodeNotices {
    private static final Pattern COMMIT = Pattern.compile("[0-9a-f]{40}");
    private static final Pattern REPOSITORY = Pattern.compile("[a-zA-Z0-9_-][a-zA-Z0-9._-]*(/[a-zA-Z0-9_-][a-zA-Z0-9._-]*)?");
    private final JdbcTemplate jdbc;
    private final NotificationService notifications;
    private final RestTemplate hub;
    private final TransactionTemplate transactions;

    public RemoteCodeNotices(JdbcTemplate jdbc, NotificationService notifications, RestTemplate hub,
                             TransactionTemplate transactions) {
        this.jdbc = jdbc;
        this.notifications = notifications;
        this.hub = hub;
        this.transactions = transactions;
    }

    private record Model(int provider, String name) {}
    private record Verdict(Model model, String node, long revision) {}
    private record Pin(Model model, String node, String commit) {}

    /** A cleared or replaced verdict must also close the task for admins who were offline. */
    @Scheduled(scheduler = "orchestratorNoticeScheduler", initialDelay = 15000, fixedDelay = 15000)
    @Transactional
    public void reconcile() {
        if (!Boolean.TRUE.equals(jdbc.queryForObject(
                "SELECT pg_try_advisory_xact_lock(hashtextextended('logos.remote_code_reviews', 0))", Boolean.class))) {
            return;
        }
        publishVerdicts(pendingVerdicts(), openReviews());
    }

    private Map<Model, Verdict> pendingVerdicts() {
        var pending = new HashMap<Model, Verdict>();
        jdbc.query("""
            SELECT mp.provider_id, mp.model_name, p.name, mp.sync_revision
            FROM model_profiles mp JOIN providers p ON p.id = mp.provider_id
            JOIN node_model_config c ON c.provider_id = mp.provider_id AND c.model_name = mp.model_name
            WHERE mp.profile->>'calibration_unsupported' = 'true'
              AND mp.profile->>'calibration_unsupported_reason' = 'requires-trust-remote-code'
            """, rs -> {
                var model = new Model(rs.getInt(1), rs.getString(2));
                pending.put(model, new Verdict(model, rs.getString(3), rs.getLong(4)));
            });
        return pending;
    }

    private List<Review> openReviews() {
        return jdbc.query("""
            SELECT n.id, type, payload->>'provider_id' AS provider, payload->>'model' AS model,
                   event_key, payload->>'pinned' AS pinned, payload->>'latest' AS latest, r.commit_hash IS NOT NULL AS declined
            FROM notifications n LEFT JOIN remote_code_rejection r
              ON r.model_name = n.payload->>'model' AND r.commit_hash = n.payload->>'latest'
            WHERE type IN ('trust_remote_code_required', 'trust_remote_code_update') AND NOT resolved
            """, (rs, i) -> new Review(rs.getLong("id"),
                new Model(rs.getInt("provider"), rs.getString("model")),
                rs.getString("type"), rs.getString("event_key"), rs.getString("pinned"), rs.getString("latest"), rs.getBoolean("declined")));
    }

    private void publishVerdicts(Map<Model, Verdict> pending, List<Review> open) {
        var pins = open.stream().anyMatch(Review::update) ? pins(null) : List.<Pin>of();
        for (var review : open) {
            var model = review.model();
            if (review.update()) {
                reconcileUpdate(review, pins);
            } else if (pending.containsKey(model) && ("orchestrator:" + key(pending.get(model))).equals(review.key())) {
                pending.remove(model);
            } else {
                notifications.resolveRemoteCodeReview(review.id());
            }
        }
        for (var verdict : pending.values()) {
            var model = verdict.model();
            publish(key(verdict), NotificationType.trust_remote_code_required,
                model.name() + " needs approval to run custom code",
                "Calibration on " + verdict.node() + " stopped. Review the code, then allow it for one commit in the model settings.",
                Map.of("model", model.name(), "provider_id", model.provider(), "node", verdict.node()));
        }
    }

    /** An update is keyed by model and offered commit. Workers may start on different pins. */
    private void reconcileUpdate(Review review, List<Pin> pins) {
        String latest = review.latest();
        if (review.declined() || latest == null || !COMMIT.matcher(latest).matches()) {
            notifications.resolveRemoteCodeReview(review.id());
            return;
        }
        var remaining = pins.stream().filter(p -> p.model().name().equals(review.model().name())
            && !p.commit().equals(latest)).toList();
        if (remaining.isEmpty()) {
            notifications.resolveRemoteCodeReview(review.id());
        } else if (remaining.stream().noneMatch(p -> p.model().equals(review.model()) && p.commit().equals(review.pinned()))) {
            var pin = remaining.getFirst();
            notifications.retargetRemoteCodeUpdate(review.id(), updateBody(pin, latest), updatePayload(pin, latest));
        }
    }

    private record Review(long id, Model model, String type, String key, String pinned, String latest, boolean declined) {
        boolean update() {
            return NotificationType.trust_remote_code_update.name().equals(type);
        }
    }

    /** Fetch outside transactions. Check the current pin and any rejection again after the network round trip. */
    @Scheduled(cron = "0 0 6 * * *", zone = "${LOGOS_MAINTENANCE_TIMEZONE:Europe/Berlin}", scheduler = "hfRecheckScheduler")
    public void checkUpdates() {
        var models = pins(null).stream().map(p -> p.model().name()).distinct().toList();
        for (String model : models) {
            String latest = latestCommit(model);
            if (latest != null) transactions.executeWithoutResult(status -> publishUpdate(model, latest));
        }
    }

    private void publishUpdate(String model, String latest) {
        if (Boolean.TRUE.equals(jdbc.queryForObject("""
                SELECT EXISTS(SELECT 1 FROM remote_code_rejection WHERE model_name = ? AND commit_hash = ?)
                """, Boolean.class, model, latest))) return;
        pins(model).stream().filter(p -> !latest.equals(p.commit())).findFirst().ifPresent(pin ->
            publish(bounded("trust-remote-code-update:" + model + ":" + latest), NotificationType.trust_remote_code_update,
                model + " has a newer commit",
                updateBody(pin, latest), updatePayload(pin, latest)));
    }

    private static String updateBody(Pin pin, String latest) {
        return pin.node() + " runs commit " + pin.commit().substring(0, 12) + ", the newest is " + latest.substring(0, 12)
            + ". Review the changes and approve the new commit, or leave the pinned one.";
    }

    private static Map<String, Object> updatePayload(Pin pin, String latest) {
        return Map.of("model", pin.model().name(), "provider_id", pin.model().provider(), "node", pin.node(),
            "pinned", pin.commit(), "latest", latest);
    }

    @JsonIgnoreProperties(ignoreUnknown = true)
    private record HubModel(String sha) {}

    private String latestCommit(String model) {
        if (!REPOSITORY.matcher(model).matches()) return null;
        try {
            var reply = hub.getForObject("https://huggingface.co/api/models/" + model, HubModel.class);
            return reply != null && reply.sha() != null && COMMIT.matcher(reply.sha()).matches() ? reply.sha() : null;
        } catch (RestClientException unavailable) {
            // Private or unreachable repositories give us no evidence of an update.
            return null;
        }
    }

    private List<Pin> pins(String model) {
        return jdbc.query("""
            SELECT c.provider_id, c.model_name, p.name, ARRAY(SELECT jsonb_array_elements_text(args.flags))
            FROM node_model_config c JOIN providers p ON p.id = c.provider_id
            CROSS JOIN LATERAL (SELECT
                (CASE WHEN jsonb_typeof(c.capability->'extra_args') = 'array'
                      THEN c.capability->'extra_args' ELSE '[]'::jsonb END) ||
                (CASE WHEN jsonb_typeof(c.overrides->'extra_args') = 'array'
                      THEN c.overrides->'extra_args' ELSE '[]'::jsonb END) AS flags) args
            WHERE (CAST(? AS text) IS NULL OR c.model_name = ?)
              AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(args.flags) AS arg
                          WHERE arg ~ '^--trust[-_]remote[-_]code$')
            ORDER BY c.provider_id, c.model_name
            """, (rs, i) -> new Pin(new Model(rs.getInt(1), rs.getString(2)), rs.getString(3),
                revision((String[]) rs.getArray(4).getArray())), model, model)
            .stream().filter(pin -> pin.commit() != null).toList();
    }

    /** Model overrides follow capability arguments. The last revision wins in either spelling. */
    static String revision(String[] args) {
        String revision = null;
        for (int i = 0; i < args.length; i++) {
            if (args[i] == null) continue;
            if ("--revision".equals(args[i]) && i + 1 < args.length) revision = args[i + 1];
            if (args[i].startsWith("--revision=")) revision = args[i].substring("--revision=".length());
        }
        return revision != null && COMMIT.matcher(revision).matches() ? revision : null;
    }

    private static String key(Verdict verdict) {
        return bounded("trust-remote-code:" + verdict.model().provider() + ":" + verdict.model().name() + ":" + verdict.revision());
    }

    private static String bounded(String key) {
        return key.length() <= 180 ? key : "remote-code:" + UUID.nameUUIDFromBytes(key.getBytes(StandardCharsets.UTF_8));
    }

    private void publish(String key, NotificationType type, String title, String body, Map<String, Object> payload) {
        if (title.codePointCount(0, title.length()) > 255) title = title.substring(0, title.offsetByCodePoints(0, 255));
        notifications.publishOnce(new PublishNotificationRequestDTO(type.name(), title, body, payload, "orchestrator",
            null, List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN))), key);
    }
}
