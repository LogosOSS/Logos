package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

public record RestartLaneRequestDTO(
        Integer providerId,
        String laneId
) {}
