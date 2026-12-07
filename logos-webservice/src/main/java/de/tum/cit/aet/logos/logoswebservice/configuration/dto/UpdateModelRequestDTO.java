package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

import java.util.List;

public record UpdateModelRequestDTO(
    Integer modelId,
    String name,
    String description,
    String tags,
    Integer weightLatency,
    Integer weightAccuracy,
    Integer weightCost,
    Integer weightQuality,
    java.util.Map<String, Integer> profileRatings,
    List<String> aliases,
    /**
     * Aliases of other models to move to this model in the same transaction
     * as the edit. Each alias keeps its id and its grants.
     */
    List<String> moveAliases
) {}
