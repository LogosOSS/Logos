package de.tum.cit.aet.logos.logoswebservice.notifications.dto;

/**
 * Payload for resolving the open notifications of one condition.
 *
 * @param type       the {@code NotificationType} value; {@code trust_remote_code_required} and
 *                   {@code trust_remote_code_update} are supported
 * @param model      the model the condition is about
 * @param providerId the worker the condition is about; not used for {@code trust_remote_code_update}
 */
public record ResolveNotificationRequestDTO(String type, String model, Integer providerId) {}
