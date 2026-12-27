package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.util.List;
import java.util.Locale;
import java.util.Map;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.scheduling.annotation.Async;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Service;

import de.tum.cit.aet.logos.logoswebservice.configuration.entity.Model;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;

@Service
public class ModelCapabilitiesUpdaterService {
    private static final Logger log = LoggerFactory.getLogger(ModelCapabilitiesUpdaterService.class);
    private final LiteLlmModelCatalog catalog;
    private final ModelRepository modelRepository;
    private final ModelCapabilitiesPersistenceService modelCapabilitiesPersistenceService;

    public ModelCapabilitiesUpdaterService(LiteLlmModelCatalog catalog,
                                           ModelRepository modelRepository,
                                           ModelCapabilitiesPersistenceService modelCapabilitiesPersistenceService) {
        this.catalog = catalog;
        this.modelRepository = modelRepository;
        this.modelCapabilitiesPersistenceService = modelCapabilitiesPersistenceService;
    }

    @Scheduled(initialDelay = 0, fixedDelay = 86_400_000)
    public void updateAllModelCapabilities() {
        List<Model> allModels = modelRepository.findAll();
        if (allModels.isEmpty()) {
            log.info("capabilities_updater: no models found in database, nothing to refresh");
            return;
        }
        var snapshot = catalog.snapshot();
        if (snapshot.isEmpty()) return;
        int count = 0;
        for (Model model : allModels) {
            if (model.getName() == null || model.getName().isBlank()) continue;
            try {
                boolean success = extractAndStoreCapabilities(snapshot, model.getId(), model.getName());
                if (success) count++;
            } catch (Exception e) {
                log.warn("capabilities_updater: failed for '{}' (id={}): {}", model.getName(), model.getId(), e.getMessage());
            }
        }
        log.info("capabilities_updater: refresh complete ({} models updated)", count);
    }

    @Async
    public void updateCapabilitiesForModelAsync(int modelId, String modelName) {
        try {
            extractAndStoreCapabilities(catalog.snapshot(), modelId, modelName);
        } catch (Exception e) {
            log.warn("capabilities_updater: async sync failed for model '{}' (id={}): {}", modelName, modelId, e.getMessage());
        }
    }

    private boolean extractAndStoreCapabilities(
            Map<String, Map<String, Object>> snapshot,
            int modelId,
            String modelName) {
        if (modelName == null || modelName.isBlank()) return false;
        String normalizedModelName = normalizeModelName(modelName);
        boolean found = false;
        boolean supportsFunctionCalling = false;
        boolean supportsVision = false;
        boolean supportsReasoning = false;
        int maxInputTokens = 0;
        for (var entry : snapshot.entrySet()) {
            String catalogKey = entry.getKey();
            if (!normalizedModelName.equals(normalizeModelName(catalogKey))) {
                continue;
            }
            Map<String, Object> modelData = entry.getValue();
            found = true;
            supportsFunctionCalling |= Boolean.TRUE.equals(
                modelData.get("supports_function_calling")
            );
            supportsVision |= Boolean.TRUE.equals(
                modelData.get("supports_vision")
            );
            supportsReasoning |= Boolean.TRUE.equals(
                modelData.get("supports_reasoning")
            );
            // Several registry entries can match one model (the bare name
            // and one per provider). A request may land on any of them, so
            // keep the smallest published window, like every other source of
            // a model's context.
            Object window = modelData.get("max_input_tokens");
            if (window instanceof Number number) {
                int tokens = number.intValue();
                if (tokens > 0 && (maxInputTokens == 0 || tokens < maxInputTokens)) {
                    maxInputTokens = tokens;
                }
            }
            log.debug(
                "capabilities_updater: matched '{}' for model '{}'",
                catalogKey,
                modelName
            );
        }
        if (!found) {
            log.debug(
                "capabilities_updater: model '{}' not found in LiteLLM catalog",
                modelName
            );
            return false;
        }
        modelCapabilitiesPersistenceService.updateModelCapabilities(
            modelId,
            supportsFunctionCalling,
            supportsVision,
            supportsReasoning,
            maxInputTokens > 0 ? maxInputTokens : null
        );
        return true;
    }

    private String normalizeModelName(String modelName) {
        String normalized = modelName.trim().toLowerCase(Locale.ROOT);
        int lastSlash = normalized.lastIndexOf('/');
        if (lastSlash >= 0) {
            normalized = normalized.substring(lastSlash + 1);
        }
        if (normalized.endsWith("-pt") || normalized.endsWith("-it")) {
            return normalized.substring(0, normalized.length() - 3);
        }
        return normalized;
    }
}
