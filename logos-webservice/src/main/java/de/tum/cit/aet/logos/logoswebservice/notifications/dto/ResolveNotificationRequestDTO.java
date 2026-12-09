package de.tum.cit.aet.logos.logoswebservice.notifications.dto;

/**
 * Payload for resolving the open notifications of one condition.
 *
 * @param type       the {@code NotificationType} value; only {@code trust_remote_code_required} is supported
 * @param model      the model the condition is about
 * @param providerId the worker the condition is about
 */
public record ResolveNotificationRequestDTO(String type, String model, Integer providerId) {}
