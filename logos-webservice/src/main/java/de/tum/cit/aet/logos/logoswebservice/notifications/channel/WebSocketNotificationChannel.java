package de.tum.cit.aet.logos.logoswebservice.notifications.channel;

import java.util.List;

import org.springframework.beans.factory.annotation.Qualifier;
import org.springframework.stereotype.Component;
import org.springframework.transaction.event.TransactionalEventListener;

import de.tum.cit.aet.logos.logoswebservice.notifications.entity.Notification;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationRecipient;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.realtime.NotificationEvent;
import de.tum.cit.aet.logos.logoswebservice.notifications.realtime.NotificationFanout;
import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationMapper;

/**
 * In-app live delivery: pushes every new notification to the open
 * {@code /ws/notifications} sockets of the people it is addressed to, on
 * whichever replica they are connected.
 */
@Component
public class WebSocketNotificationChannel implements NotificationChannel {

    private final NotificationFanout fanout;
    private final NotificationMapper mapper;

    public WebSocketNotificationChannel(@Qualifier(NotificationFanout.BEAN_NAME) NotificationFanout fanout,
                                        NotificationMapper mapper) {
        this.fanout = fanout;
        this.mapper = mapper;
    }

    /** A resolved incident updates the same inbox item on every connected replica after commit. */
    @TransactionalEventListener
    public void onReadUpdate(NotificationEvent event) {
        fanout.publish(event);
    }

    @Override
    public String name() {
        return "websocket";
    }

    @Override
    public boolean handles(NotificationType type) {
        return true;
    }

    @Override
    public void deliver(Notification notification, List<NotificationRecipient> recipients) {
        fanout.publish(new NotificationEvent(
            notification.getId(), mapper.toWire(mapper.toDto(notification, false))));
    }
}
