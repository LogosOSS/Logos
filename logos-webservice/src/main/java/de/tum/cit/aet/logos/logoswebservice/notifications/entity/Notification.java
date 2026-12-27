package de.tum.cit.aet.logos.logoswebservice.notifications.entity;

import java.time.Instant;

import org.hibernate.annotations.JdbcTypeCode;
import org.hibernate.type.SqlTypes;

import jakarta.persistence.Column;
import jakarta.persistence.Entity;
import jakarta.persistence.EnumType;
import jakarta.persistence.Enumerated;
import jakarta.persistence.GeneratedValue;
import jakarta.persistence.GenerationType;
import jakarta.persistence.Id;
import jakarta.persistence.Table;

/**
 * One stored event: what happened, who triggered it, and when. The event
 * specific details live in {@link #payload}; the audience is on
 * {@code notification_recipients}, and per-user read state on
 * {@code notification_reads}.
 */
@Entity
@Table(name = "notifications")
public class Notification {

    private static final String RESOLVED_BILLING_KEY = "webservice:billing-resolved:";
    private static final String RESOLVED_GATED_KEY = "webservice:gated-resolved:";

    @Id
    @GeneratedValue(strategy = GenerationType.IDENTITY)
    private Long id;

    @Enumerated(EnumType.STRING)
    @Column(nullable = false)
    private NotificationType type;

    @Column(nullable = false)
    private String title;

    private String body;

    /** Event-specific structured data, stored as JSONB and surfaced as-is. */
    @JdbcTypeCode(SqlTypes.JSON)
    @Column(columnDefinition = "jsonb")
    private String payload;

    /** Which service emitted it: {@code webservice} or {@code orchestrator}. */
    @Column(nullable = false)
    private String source;

    @Column(length = 200)
    private String eventKey;

    private Integer actorUserId;

    @Column(nullable = false)
    private Instant createdAt;

    /**
     * Persisted shared completion: set once the task the notice announced is
     * done. Unlike per-user read markers it covers everyone addressed to the
     * notice, including recipients who join the audience afterwards.
     */
    @Column(nullable = false)
    private boolean resolved;

    /** Closing an incident frees the group key so a later settlement can start a new delivery. */
    public void closeBillingIncident() {
        eventKey = RESOLVED_BILLING_KEY + id;
    }

    public boolean isResolvedBillingNotice() {
        return (type == NotificationType.cloud_billing_fallback || type == NotificationType.cloud_billing_unknown)
            && (RESOLVED_BILLING_KEY + id).equals(eventKey);
    }

    /**
     * A gated-model request is resolved once the repository is readable again
     * (the access was accepted): the task that produced the notification is
     * done, so it stops counting as unread for every admin, not just the one
     * who acted.
     */
    public void closeGatedRequest() {
        eventKey = RESOLVED_GATED_KEY + id;
    }

    public boolean isResolvedGatedRequest() {
        return type == NotificationType.gated_model_requested
            && (RESOLVED_GATED_KEY + id).equals(eventKey);
    }

    /** Whether any condition that produced this notification has been resolved. */
    public boolean isResolved() {
        return resolved || isResolvedBillingNotice() || isResolvedGatedRequest();
    }

    /** Mark the notice resolved for every recipient it is addressed to. */
    public void markResolved() {
        resolved = true;
    }

    public boolean getResolved() { return resolved; }
    public void setResolved(boolean resolved) { this.resolved = resolved; }

    public Long getId() { return id; }
    public NotificationType getType() { return type; }
    public String getTitle() { return title; }
    public String getBody() { return body; }
    public String getPayload() { return payload; }
    public String getSource() { return source; }
    public String getEventKey() { return eventKey; }
    public Integer getActorUserId() { return actorUserId; }
    public Instant getCreatedAt() { return createdAt; }

    public void setId(Long id) { this.id = id; }
    public void setType(NotificationType type) { this.type = type; }
    public void setTitle(String title) { this.title = title; }
    public void setBody(String body) { this.body = body; }
    public void setPayload(String payload) { this.payload = payload; }
    public void setSource(String source) { this.source = source; }
    public void setEventKey(String eventKey) { this.eventKey = eventKey; }
    public void setActorUserId(Integer actorUserId) { this.actorUserId = actorUserId; }
    public void setCreatedAt(Instant createdAt) { this.createdAt = createdAt; }
}
