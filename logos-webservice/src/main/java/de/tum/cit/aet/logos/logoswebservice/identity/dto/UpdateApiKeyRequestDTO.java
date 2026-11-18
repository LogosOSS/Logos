package de.tum.cit.aet.logos.logoswebservice.identity.dto;

public record UpdateApiKeyRequestDTO(
    String environment,
    String environmentType,
    String log,
    Long budgetLimitMicroCents,
    Integer cloudRpmLimit,
    Integer cloudTpmLimit,
    Integer localRpmLimit,
    Integer localTpmLimit,
    Boolean useCustomPermissions
) {}
