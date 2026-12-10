package de.tum.cit.aet.logos.logoswebservice.notifications.auth;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.stereotype.Component;

import jakarta.annotation.PostConstruct;

/**
 * The credential of the orchestrator's notification door.
 *
 * <p>Every call of the door writes to other people's inboxes — publishing
 * ({@code POST /internal/notifications}) and resolving a notice alike — so each
 * one uses this credential and nothing else. The calls must not reuse
 * {@code LOGOS_INTERNAL_SECRET}: that one value also opens the orchestrator's
 * internal endpoints and the gateway's, and it is handed to components that
 * run far less trusted code than the orchestrator. A leaked value must not be
 * able to post or resolve notifications, and rotating this credential must not
 * disturb the other internal doors.
 *
 * <p>The credential is a bearer value in {@code Authorization}, compared in
 * constant time. When it is not configured the door is closed: every request is
 * unauthorized rather than accepted, and the service says so once at startup —
 * a deployment that does not set the credential loses every notification
 * without an error anywhere else.
 */
@Component
public class InternalNotificationAuthorizer {

    private static final Logger LOG = LoggerFactory.getLogger(InternalNotificationAuthorizer.class);
    private static final String BEARER = "Bearer ";

    private final String secret;

    public InternalNotificationAuthorizer(
            @Value("${logos.notifications.internal-secret:}") String secret) {
        this.secret = secret == null ? "" : secret;
    }

    @PostConstruct
    void reportUnconfiguredCredential() {
        if (secret.isBlank()) {
            LOG.warn("logos.notifications.internal-secret is not set: the orchestrator cannot publish or resolve "
                + "notifications. Set LOGOS_NOTIFICATIONS_SECRET on the service and on the orchestrator.");
        }
    }

    /**
     * Whether the given {@code Authorization} header carries the configured
     * credential.
     *
     * @param authorization the raw header value, or {@code null}
     */
    public boolean authorized(String authorization) {
        if (secret.isBlank() || authorization == null || !authorization.startsWith(BEARER)) {
            return false;
        }
        return MessageDigest.isEqual(
            secret.getBytes(StandardCharsets.UTF_8),
            authorization.substring(BEARER.length()).getBytes(StandardCharsets.UTF_8));
    }
}
