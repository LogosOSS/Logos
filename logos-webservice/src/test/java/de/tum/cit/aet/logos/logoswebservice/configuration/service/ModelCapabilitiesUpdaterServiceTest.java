package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

import java.util.List;
import java.util.Map;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

import de.tum.cit.aet.logos.logoswebservice.configuration.entity.Model;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;

class ModelCapabilitiesUpdaterServiceTest {

    private LiteLlmModelCatalog catalog;
    private ModelRepository modelRepository;
    private ModelCapabilitiesPersistenceService persistenceService;
    private ModelCapabilitiesUpdaterService service;

    @BeforeEach
    void setUp() {
        modelRepository = mock(ModelRepository.class);
        persistenceService = mock(ModelCapabilitiesPersistenceService.class);
        catalog = mock(LiteLlmModelCatalog.class);
        service = new ModelCapabilitiesUpdaterService(catalog, modelRepository, persistenceService);
    }

    private Model model(int id, String name) {
        Model m = mock(Model.class);
        when(m.getId()).thenReturn(id);
        when(m.getName()).thenReturn(name);
        return m;
    }

    @Test
    void windowIsTheSmallestAcrossMatchingRegistryEntries() {
        // The bare name and the provider-prefixed entries all match one model
        // (normalization strips the prefix); the request may land on any of
        // them, so the smallest published window is what gets stored.
        when(catalog.snapshot()).thenReturn(Map.of(
            "example-chat", Map.of("max_input_tokens", 1050000, "supports_function_calling", true),
            "region/example-chat", Map.of("max_input_tokens", 1000000)));
        Model m = model(7, "example-chat");
        when(modelRepository.findAll()).thenReturn(List.of(m));

        service.updateAllModelCapabilities();

        verify(persistenceService).updateModelCapabilities(7, true, false, false, 1000000);
    }

    @Test
    void modelUnknownToTheCatalogIsNotTouched() {
        when(catalog.snapshot()).thenReturn(Map.of(
            "some-other-model", Map.of("max_input_tokens", 131072)));
        Model m = model(7, "never-listed-model");
        when(modelRepository.findAll()).thenReturn(List.of(m));

        service.updateAllModelCapabilities();

        verifyNoInteractions(persistenceService);
    }

    @Test
    void catalogEntryWithoutAWindowStoresNull() {
        // The flags are written whenever the catalog knows the model, and a
        // missing window must clear whatever an older refresh recorded.
        when(catalog.snapshot()).thenReturn(Map.of(
            "windowless-model", Map.of("supports_vision", true)));
        Model m = model(3, "windowless-model");
        when(modelRepository.findAll()).thenReturn(List.of(m));

        service.updateAllModelCapabilities();

        verify(persistenceService).updateModelCapabilities(3, false, true, false, null);
    }

    @Test
    void missingCatalogLeavesPersistedCapabilitiesAlone() {
        when(catalog.snapshot()).thenReturn(Map.of());
        Model m = model(9, "example-model");
        when(modelRepository.findAll()).thenReturn(List.of(m));

        service.updateAllModelCapabilities();
        service.updateCapabilitiesForModelAsync(9, "example-model");

        verifyNoInteractions(persistenceService);
    }
}
