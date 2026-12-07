package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

/** Moves the alias with this name (case-insensitive) to the model with this id. */
public record MoveModelAliasRequestDTO(String alias, Integer modelId) {}
