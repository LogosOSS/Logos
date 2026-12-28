package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelCapabilitiesRepository;

@Service
public class ModelCapabilitiesPersistenceService {

    private final ModelCapabilitiesRepository modelCapabilitiesRepository;

    public ModelCapabilitiesPersistenceService(
            ModelCapabilitiesRepository modelCapabilitiesRepository) {
        this.modelCapabilitiesRepository = modelCapabilitiesRepository;
    }

    @Transactional
    public void updateModelCapabilities(
            int modelId,
            boolean supportsFunctionCalling,
            boolean supportsVision,
            boolean supportsReasoning,
            Integer maxInputTokens) {

        modelCapabilitiesRepository.upsert(
            modelId, supportsFunctionCalling, supportsVision, supportsReasoning, maxInputTokens);
    }
}
