package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

import java.util.List;

public record CloudProviderOrderDTO(List<Integer> expectedProviderIds, List<Integer> providerIds) {}
