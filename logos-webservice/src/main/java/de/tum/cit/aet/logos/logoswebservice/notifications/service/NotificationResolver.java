package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import org.springframework.context.ApplicationEventPublisher;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.notifications.entity.Notification;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.realtime.NotificationEvent;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRepository;

/**
 * Closes an orchestrator task notification once its condition is resolved. The
 * notification stays in the inbox history and counts as read for every
 * recipient, including users who were offline when it was resolved.
 */
@Service
public class NotificationResolver {

    private static final String ORCHESTRATOR_SCOPE = "orchestrator:";

    private final NotificationRepository notifications;
    private final NotificationMapper mapper;
    private final ApplicationEventPublisher events;

    public NotificationResolver(NotificationRepository notifications, NotificationMapper mapper,
                                ApplicationEventPublisher events) {
        this.notifications = notifications;
        this.mapper = mapper;
        this.events = events;
    }

    /**
     * Resolve the restore alert the orchestrator published under {@code eventKey}.
     *
     * @return true if an open alert was closed; false when there is none (never sent, or already closed)
     */
    @Transactional
    public boolean resolveLaneRestore(String eventKey) {
        if (eventKey == null || eventKey.isBlank() || eventKey.length() > 180) {
            throw new IllegalArgumentException("Invalid notification event key");
        }
        String scopedKey = ORCHESTRATOR_SCOPE + eventKey;
        notifications.lockEventKey(scopedKey);
        Notification notice = notifications.findByEventKey(scopedKey).orElse(null);
        if (notice == null || notice.getType() != NotificationType.lane_restore_failed) {
            return false;
        }
        notice.closeRestoreIncident();
        notifications.saveAndFlush(notice);
        events.publishEvent(new NotificationEvent(notice.getId(), mapper.toWire(mapper.toDto(notice, true))));
        return true;
    }
}
