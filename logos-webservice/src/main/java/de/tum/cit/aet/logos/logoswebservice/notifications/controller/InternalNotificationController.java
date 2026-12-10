package de.tum.cit.aet.logos.logoswebservice.notifications.controller;

import java.util.Map;

import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestHeader;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RestController;

import de.tum.cit.aet.logos.logoswebservice.notifications.auth.InternalNotificationAuthorizer;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationService;

/**
 * Emission endpoint called by the orchestrator, gated on the notification
 * door's own credential rather than on the shared internal secret (it is not a
 * JWT, so the resource-server chain must not run for this path — see
 * SecurityConfig). The source is forced to {@code orchestrator}: whatever the
 * caller claims, this endpoint is the orchestrator's door.
 */
@RestController
@RequestMapping("/internal")
public class InternalNotificationController {

    private final NotificationService service;
    private final InternalNotificationAuthorizer authorizer;

    public InternalNotificationController(
            NotificationService service,
            InternalNotificationAuthorizer authorizer) {
        this.service = service;
        this.authorizer = authorizer;
    }

    @PostMapping("/notifications")
    public ResponseEntity<?> publish(
            @RequestHeader(value = "Authorization", required = false) String authorization,
            @RequestHeader(value = "Idempotency-Key", required = false) String eventKey,
            @RequestBody PublishNotificationRequestDTO request) {
        if (!authorizer.authorized(authorization)) {
            return ResponseEntity.status(401).body(Map.of("error", "unauthorized"));
        }
        PublishNotificationRequestDTO fromOrchestrator = new PublishNotificationRequestDTO(
            request.type(),
            request.title(),
            request.body(),
            request.payload(),
            "orchestrator",
            request.actorUserId(),
            request.targets());
        try {
            long id = eventKey == null ? service.publish(fromOrchestrator) : service.publishOnce(fromOrchestrator, eventKey);
            return ResponseEntity.ok(Map.of("status", "accepted", "id", id));
        } catch (IllegalArgumentException e) {
            return ResponseEntity.badRequest().body(Map.of("error", e.getMessage()));
        }
    }
}
