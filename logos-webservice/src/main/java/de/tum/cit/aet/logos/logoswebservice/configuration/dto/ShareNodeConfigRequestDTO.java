package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

import java.util.List;

/**
 * The nodes that take the configuration of a model from the node providerId.
 * targets lists nodes to add, target one node to remove. disconnect also deletes the configuration of the model on the removed node.
 */
public record ShareNodeConfigRequestDTO(
    Integer providerId,
    String model,
    List<Integer> targets,
    Integer target,
    Boolean disconnect
) {}
