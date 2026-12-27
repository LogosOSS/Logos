package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.lenient;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Clock;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.configuration.entity.CloudProviderType;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.Model;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelProvider;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.Provider;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TokenPrice;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TokenType;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TokenPriceRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TokenTypeRepository;

class PriceUpdaterServiceTest {

    private TokenTypeRepository tokenTypeRepository;
    private TokenPriceRepository tokenPriceRepository;
    private PriceUpdaterService service;
    private final List<TokenPrice> saved = new ArrayList<>();

    private record SavedPrice(String type, String unit, long minCtx, String tier, long price) {}

    @BeforeEach
    void setUp() {
        tokenTypeRepository = mock(TokenTypeRepository.class);
        tokenPriceRepository = mock(TokenPriceRepository.class);
        saved.clear();

        when(tokenTypeRepository.findByName(any())).thenAnswer(inv -> {
            TokenType tt = mock(TokenType.class);
            lenient().when(tt.getId()).thenReturn(1);
            lenient().when(tt.getName()).thenReturn(inv.getArgument(0, String.class));
            // stash the name so the saved TokenPrice can be matched back
            return Optional.of(namedType(inv.getArgument(0)));
        });
        when(tokenPriceRepository
            .findTopByModelIdAndTypeIdAndProviderIdAndUnitAndMinContextTokensAndServiceTierOrderByValidFromDesc(
                any(), any(), any(), any(), any(), any()))
            .thenReturn(Optional.empty());
        when(tokenPriceRepository.save(any())).thenAnswer(inv -> {
            saved.add(inv.getArgument(0));
            return inv.getArgument(0);
        });

        service = new PriceUpdaterService(mock(LiteLlmModelCatalog.class),
            mock(ModelRepository.class), mock(ModelProviderRepository.class),
            mock(ProviderRepository.class), tokenTypeRepository, tokenPriceRepository);
    }

    // findByName is stubbed to return a TokenType carrying its name so we can map
    // a saved TokenPrice (which only holds typeId) back to a readable quantity.
    private final java.util.Map<Integer, String> typeNames = new java.util.HashMap<>();

    private TokenType namedType(String name) {
        int id = typeNames.size() + 1;
        typeNames.put(id, name);
        TokenType tt = new TokenType(name);
        try {
            var f = TokenType.class.getDeclaredField("id");
            f.setAccessible(true);
            f.set(tt, id);
        } catch (ReflectiveOperationException e) {
            throw new RuntimeException(e);
        }
        return tt;
    }

    private List<SavedPrice> ingest(Map<String, Object> catalog) {
        service.ingestCatalog(1, 1, "m", catalog, Instant.parse("2026-09-01T00:00:00Z"));
        return savedPrices();
    }

    private List<SavedPrice> savedPrices() {
        return saved.stream()
            .map(p -> new SavedPrice(typeNames.get(p.getTypeId()), p.getUnit(),
                p.getMinContextTokens(), p.getServiceTier(), p.getPricePerKUnit()))
            .toList();
    }

    @Test
    void ingestsCacheWriteCharacterRequestAndTierRows() {
        List<SavedPrice> rows = ingest(Map.ofEntries(
            Map.entry("input_cost_per_token", 2.0e-6),
            Map.entry("output_cost_per_token", 8.0e-6),
            Map.entry("cache_creation_input_token_cost", 2.5e-6),
            Map.entry("cache_creation_input_token_cost_above_1hr", 4.0e-6),
            Map.entry("input_cost_per_token_above_200k_tokens", 4.0e-6),
            Map.entry("output_cost_per_token_flex", 4.0e-6),
            Map.entry("input_cost_per_character", 1.25e-7),
            Map.entry("input_cost_per_pixel", 2.0e-7),
            Map.entry("output_cost_per_pixel", 4.0e-7),
            Map.entry("input_cost_per_request", 5.0e-3),
            Map.entry("input_cost_per_token_cache_hit", 1.0e-7),
            Map.entry("input_cost_per_query", 1.0e-3),
            Map.entry("output_cost_per_image", 4.0e-2),
            Map.entry("input_cost_per_audio_per_second", 1.4e-4),
            Map.entry("output_cost_per_second", 2.4e-4),
            Map.entry("output_cost_per_second_1080p", 3.4e-4),
            Map.entry("input_cost_per_video_per_second", 4.4e-4),
            Map.entry("output_cost_per_video_token", 7.0e-7),
            Map.entry("google_maps_grounding_cost_per_query", 1.4e-2),
            Map.entry("code_interpreter_cost_per_session", 3.0e-2),
            Map.entry("cache_read_input_audio_token_cost", 3.0e-7),
            Map.entry("cache_creation_input_audio_token_cost", 4.0e-7),
            Map.entry("input_cost_per_image_token", 5.0e-7),
            Map.entry("output_cost_per_image_token", 6.0e-7),
            Map.entry("ocr_cost_per_credit", 7.0e-3),
            Map.entry("annotation_cost_per_page", 8.0e-3)
        ));

        assertThat(rows).contains(
            new SavedPrice("billed_input_uncached",       "token",     0,      "default", Math.round(2.0e-6 * 1e11)),
            new SavedPrice("billed_output_text",          "token",     0,      "default", Math.round(8.0e-6 * 1e11)),
            new SavedPrice("billed_input_cache_write",    "token",     0,      "default", Math.round(2.5e-6 * 1e11)),
            new SavedPrice("billed_input_cache_write_1h", "token",     0,      "default", Math.round(4.0e-6 * 1e11)),
            new SavedPrice("billed_input_uncached",       "token",     200000, "default", Math.round(4.0e-6 * 1e11)),
            new SavedPrice("billed_output_text",          "token",     0,      "flex",    Math.round(4.0e-6 * 1e11)),
            new SavedPrice("billed_input_characters",     "character", 0,      "default", Math.round(1.25e-7 * 1e11)),
            new SavedPrice("billed_input_pixels",         "pixel",     0,      "default", Math.round(2.0e-7 * 1e11)),
            new SavedPrice("billed_output_pixels",        "pixel",     0,      "default", Math.round(4.0e-7 * 1e11)),
            new SavedPrice("billed_requests",             "request",     0, "default", Math.round(5.0e-3 * 1e11)),
            new SavedPrice("billed_input_cache_read",     "token",       0, "default", Math.round(1.0e-7 * 1e11)),
            new SavedPrice("billed_search_queries",       "query",       0, "default", Math.round(1.0e-3 * 1e11)),
            new SavedPrice("billed_output_images",        "image",       0, "default", Math.round(4.0e-2 * 1e11)),
            new SavedPrice("audio_milliseconds",          "millisecond", 0, "default", Math.round(1.4e-4 * 1e8)),
            new SavedPrice("billed_output_milliseconds", "millisecond", 0, "default", Math.round(2.4e-4 * 1e8)),
            new SavedPrice("billed_output_milliseconds_1080p", "millisecond", 0, "default", Math.round(3.4e-4 * 1e8)),
            new SavedPrice("billed_input_video_milliseconds", "millisecond", 0, "default", Math.round(4.4e-4 * 1e8)),
            new SavedPrice("billed_output_video_tokens", "token", 0, "default", Math.round(7.0e-7 * 1e11)),
            new SavedPrice("billed_google_maps_queries", "query", 0, "default", Math.round(1.4e-2 * 1e11)),
            new SavedPrice("billed_code_interpreter_sessions", "session", 0, "default", Math.round(3.0e-2 * 1e11)),
            new SavedPrice("billed_input_audio_cache_read", "token", 0, "default", Math.round(3.0e-7 * 1e11)),
            new SavedPrice("billed_input_audio_cache_write", "token", 0, "default", Math.round(4.0e-7 * 1e11)),
            new SavedPrice("billed_input_image_tokens", "token", 0, "default", Math.round(5.0e-7 * 1e11)),
            new SavedPrice("billed_output_image_tokens", "token", 0, "default", Math.round(6.0e-7 * 1e11)),
            new SavedPrice("billed_ocr_pages", "page", 0, "default", Math.round(7.0e-3 * 1e11)),
            new SavedPrice("billed_annotation_pages", "page", 0, "default", Math.round(8.0e-3 * 1e11))
        );
    }

    @Test
    void millisecondUnitKeepsLegacyScale() {
        List<SavedPrice> rows = ingest(Map.of("input_cost_per_second", 6.0e-6));
        assertThat(rows).containsExactly(
            new SavedPrice("audio_milliseconds", "millisecond", 0, "default", Math.round(6.0e-6 * 1e8)));
    }

    @Test
    void mapsLegacyDallEGenerationPriceToDeliveredOutputImages() {
        List<SavedPrice> rows = ingest(Map.of(
            "mode", "image_generation",
            "input_cost_per_image", 4.0e-2));

        assertThat(rows).containsExactly(
            new SavedPrice("billed_output_images", "image", 0, "default", Math.round(4.0e-2 * 1e11)));
    }

    @Test
    void preservesInputImagePriceOutsideImageGenerationMode() {
        List<SavedPrice> rows = ingest(Map.of(
            "mode", "chat",
            "input_cost_per_image", 4.0e-2));

        assertThat(rows).containsExactly(
            new SavedPrice("billed_input_images", "image", 0, "default", Math.round(4.0e-2 * 1e11)));
    }

    @Test
    void routesAudioSpeechOutputCharacterPriceToRequestCharacters() {
        List<SavedPrice> rows = ingest(Map.of(
            "mode", "audio_speech",
            "output_cost_per_character", 1.0e-5));

        assertThat(rows).containsExactly(
            new SavedPrice("billed_input_characters", "character", 0, "default", Math.round(1.0e-5 * 1e11)));
    }

    @Test
    void audioSpeechInputCharacterPriceWinsOverOutputAliasRegardlessOfCatalogOrder() {
        Map<String, Object> catalog = new LinkedHashMap<>();
        catalog.put("mode", "audio_speech");
        catalog.put("output_cost_per_character", 1.0e-5);
        catalog.put("input_cost_per_character", 2.0e-5);

        assertThat(ingest(catalog)).containsExactly(
            new SavedPrice("billed_input_characters", "character", 0, "default", Math.round(2.0e-5 * 1e11)));
    }

    @Test
    void preservesOutputCharacterPriceOutsideAudioSpeechMode() {
        List<SavedPrice> rows = ingest(Map.of(
            "mode", "chat",
            "output_cost_per_character", 1.0e-5));

        assertThat(rows).containsExactly(
            new SavedPrice("billed_output_characters", "character", 0, "default", Math.round(1.0e-5 * 1e11)));
    }

    @Test
    void ignoresAbsentNullCostDimensions() {
        Map<String, Object> catalog = new LinkedHashMap<>();
        catalog.put("input_cost_per_audio_token", null);
        catalog.put("input_cost_per_token", 1.0e-6);
        assertThat(ingest(catalog))
            .containsExactly(new SavedPrice(
                "billed_input_uncached", "token", 0, "default", Math.round(1.0e-6 * 1e11)));
    }

    @Test
    void expandsStructuredGuardrailUnitPrices() {
        assertThat(ingest(Map.of("guardrail_cost_per_unit", Map.of(
            "contentPolicyUnits", 1.5e-4,
            "topicPolicyUnits", 2.5e-4))))
            .containsExactlyInAnyOrder(
                new SavedPrice("billed_guardrail_contentPolicyUnits", "unit", 0, "default", Math.round(1.5e-4 * 1e11)),
                new SavedPrice("billed_guardrail_topicPolicyUnits", "unit", 0, "default", Math.round(2.5e-4 * 1e11)));
    }

    @Test
    void collapsesEqualStructuredSearchContextPrices() {
        List<SavedPrice> rows = ingest(Map.of(
            "search_context_cost_per_query", Map.of(
                "search_context_size_low", 0.01,
                "search_context_size_medium", 0.01,
                "search_context_size_high", 0.01)));
        assertThat(rows).containsExactlyInAnyOrder(
            new SavedPrice("billed_search_queries_low", "query", 0, "default", Math.round(0.01 * 1e11)),
            new SavedPrice("billed_search_queries", "query", 0, "default", Math.round(0.01 * 1e11)),
            new SavedPrice("billed_search_queries_high", "query", 0, "default", Math.round(0.01 * 1e11)));
    }

    @Test
    void preservesDifferentStructuredSearchContextPrices() {
        assertThat(ingest(Map.of(
            "search_context_cost_per_query", Map.of(
                "search_context_size_low", 0.01,
                "search_context_size_high", 0.02))))
            .containsExactlyInAnyOrder(
                new SavedPrice("billed_search_queries_low", "query", 0, "default", Math.round(0.01 * 1e11)),
                new SavedPrice("billed_search_queries_high", "query", 0, "default", Math.round(0.02 * 1e11)));
    }

    @Test
    void aliasedKeysForOneDimensionPersistExactlyOneRow() {
        // cache_read_input_token_cost and input_cost_per_token_cache_hit both map
        // to billed_input_cache_read; the canonical key wins and only its row is
        // persisted, so the effective rate cannot depend on row order.
        List<SavedPrice> rows = ingest(Map.ofEntries(
            Map.entry("cache_read_input_token_cost", 3.0e-7),
            Map.entry("input_cost_per_token_cache_hit", 9.9e-7),
            Map.entry("search_context_cost_per_query", 1.0e-3),
            Map.entry("input_cost_per_query", 5.0e-3),
            Map.entry("input_cost_per_audio_per_second", 1.4e-4),
            Map.entry("input_cost_per_second", 9.0e-4),
            Map.entry("output_cost_per_video_per_second", 2.4e-4),
            Map.entry("output_cost_per_second", 9.0e-4),
            Map.entry("ocr_cost_per_page", 7.0e-3),
            Map.entry("ocr_cost_per_credit", 9.0e-3)
        ));

        assertThat(rows.stream().filter(r -> r.type().equals("billed_input_cache_read")).toList())
            .containsExactly(new SavedPrice("billed_input_cache_read", "token", 0, "default",
                Math.round(3.0e-7 * 1e11)));
        assertThat(rows.stream().filter(r -> r.type().equals("billed_search_queries")).toList())
            .containsExactly(new SavedPrice("billed_search_queries", "query", 0, "default",
                Math.round(1.0e-3 * 1e11)));
        assertThat(rows.stream().filter(r -> r.type().equals("audio_milliseconds")).toList())
            .containsExactly(new SavedPrice("audio_milliseconds", "millisecond", 0, "default",
                Math.round(1.4e-4 * 1e8)));
        assertThat(rows.stream().filter(r -> r.type().equals("billed_output_milliseconds")).toList())
            .containsExactly(new SavedPrice("billed_output_milliseconds", "millisecond", 0, "default",
                Math.round(2.4e-4 * 1e8)));
        assertThat(rows.stream().filter(r -> r.type().equals("billed_ocr_pages")).toList())
            .containsExactly(new SavedPrice("billed_ocr_pages", "page", 0, "default",
                Math.round(7.0e-3 * 1e11)));
    }

    @Test
    void firstFetchStampsFetchTime_notEpoch() {
        service.ingestCatalog(1, 1, "m", Map.of("input_cost_per_token", 2.0e-6),
            Instant.parse("2026-09-01T00:00:00Z"));
        assertThat(saved).hasSize(1);
        assertThat(saved.get(0).getValidFrom()).isEqualTo(Instant.parse("2026-09-01T00:00:00Z"));
    }

    @Test
    void zeroPriceCreatesGenerationInsteadOfLeavingOldPriceActive() {
        List<SavedPrice> rows = ingest(Map.of("input_cost_per_token", 0.0));
        assertThat(rows).containsExactly(
            new SavedPrice("billed_input_uncached", "token", 0, "default", 0));
    }
    @Test
    void ingestsCitationDbuAndVideoIntervalPrices() {
        List<SavedPrice> rows = ingest(Map.of(
            "citation_cost_per_token", 2.0e-6,
            "input_dbu_cost_per_token", 3.0e-6,
            "output_dbu_cost_per_token", 4.0e-6,
            "input_cost_per_video_per_second_above_8s_interval", 5.0e-4,
            "input_cost_per_video_per_second_above_15s_interval", 6.0e-4
        ));
        assertThat(rows).contains(
            new SavedPrice("billed_citation_tokens", "token", 0, "default", Math.round(2.0e-6 * 1e11)),
            new SavedPrice("billed_input_uncached", "token", 0, "default", Math.round(3.0e-6 * 1e11)),
            new SavedPrice("billed_output_text", "token", 0, "default", Math.round(4.0e-6 * 1e11)),
            new SavedPrice("billed_input_video_milliseconds_above_8s", "millisecond", 0, "default", Math.round(5.0e-4 * 1e8)),
            new SavedPrice("billed_input_video_milliseconds_above_15s", "millisecond", 0, "default", Math.round(6.0e-4 * 1e8))
        );
    }

    @Test
    void plainTokenPricesWinOverDbuPricesDeterministically() {
        List<SavedPrice> rows = ingest(Map.of(
            "input_dbu_cost_per_token", 9.0e-6,
            "input_cost_per_token", 2.0e-6,
            "output_dbu_cost_per_token", 8.0e-6,
            "output_cost_per_token", 3.0e-6
        ));
        assertThat(rows).containsExactlyInAnyOrder(
            new SavedPrice("billed_input_uncached", "token", 0, "default", Math.round(2.0e-6 * 1e11)),
            new SavedPrice("billed_output_text", "token", 0, "default", Math.round(3.0e-6 * 1e11))
        );
    }

    @Test
    void perPromptSearchMetadataChangesThePricedQuantity() {
        List<SavedPrice> rows = ingest(Map.of(
            "web_search_billing_unit", "per_prompt",
            "input_cost_per_query", 1.0e-3
        ));
        assertThat(rows).containsExactly(
            new SavedPrice("billed_search_prompts", "request", 0, "default", Math.round(1.0e-3 * 1e11))
        );
    }

    @Test
    void batchKeysBecomeBatchTierRowsAlongsideTheStandardRate() {
        // Batch result rows are booked with service_tier 'batch', so the
        // provider's discounted rate has to reach token_prices under that tier
        // rather than being dropped as an unknown key.
        List<SavedPrice> rows = ingest(Map.of(
            "input_cost_per_token", 2.0e-7,
            "output_cost_per_token", 1.2e-6,
            "input_cost_per_token_batches", 1.0e-7,
            "output_cost_per_token_batches", 6.0e-7
        ));
        assertThat(rows).containsExactlyInAnyOrder(
            new SavedPrice("billed_input_uncached", "token", 0, "default", Math.round(2.0e-7 * 1e11)),
            new SavedPrice("billed_output_text", "token", 0, "default", Math.round(1.2e-6 * 1e11)),
            new SavedPrice("billed_input_uncached", "token", 0, "batch", Math.round(1.0e-7 * 1e11)),
            new SavedPrice("billed_output_text", "token", 0, "batch", Math.round(6.0e-7 * 1e11))
        );
    }

    @Test
    @SuppressWarnings("unchecked")
    void pricesAndCapabilitiesShareOneDownloadAcrossScheduledAndAsyncUpdates() throws Exception {
        HttpClient client = mock(HttpClient.class);
        HttpResponse<String> response = mock(HttpResponse.class);
        when(response.statusCode()).thenReturn(200);
        when(response.body()).thenReturn("""
            {"azure/example-image":{"cache_read_input_image_token_cost":0.000002,
                                    "output_cost_per_image_token":0.000032},
             "example-image":{"output_cost_per_image_token":0.000099,"supports_vision":true,"max_input_tokens":8192}}
            """);
        when(client.send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class))).thenReturn(response);
        var catalog = new LiteLlmModelCatalog(new ObjectMapper(), client, Clock.systemUTC(), true);
        var models = mock(ModelRepository.class);
        var links = mock(ModelProviderRepository.class);
        var providers = mock(ProviderRepository.class);
        var capabilities = mock(ModelCapabilitiesPersistenceService.class);
        Model model = mock(Model.class);
        when(model.getId()).thenReturn(1);
        when(model.getName()).thenReturn("Example-Image");
        when(models.findById(1)).thenReturn(Optional.of(model));
        when(models.findAll()).thenReturn(List.of(model));
        Provider provider = mock(Provider.class);
        when(provider.getId()).thenReturn(2);
        when(provider.getCloudProviderType()).thenReturn(CloudProviderType.azure);
        when(providers.findByCloudProviderTypeIsNotNull()).thenReturn(List.of(provider));
        ModelProvider link = new ModelProvider();
        link.setModelId(1);
        when(links.findByProviderId(2)).thenReturn(List.of(link));

        var prices = new PriceUpdaterService(catalog, models, links, providers, tokenTypeRepository, tokenPriceRepository);
        var updater = new ModelCapabilitiesUpdaterService(catalog, models, capabilities);
        prices.updateAllModelPrices();
        updater.updateAllModelCapabilities();
        updater.updateCapabilitiesForModelAsync(3, "local/example-image-it");

        assertThat(savedPrices()).containsExactlyInAnyOrder(
            new SavedPrice("billed_input_image_cache_read", "token", 0, "default", 200000),
            new SavedPrice("billed_output_image_tokens", "token", 0, "default", 3200000));
        verify(capabilities).updateModelCapabilities(1, false, true, false, 8192);
        verify(capabilities).updateModelCapabilities(3, false, true, false, 8192);
        verify(client).send(any(HttpRequest.class), any(HttpResponse.BodyHandler.class));
    }

    @Test
    void aModelWithoutABatchRateGetsNoBatchRow() {
        // The price lookup falls back to the standard rate, which over- rather
        // than under-charges a batch whose model has no published batch price.
        List<SavedPrice> rows = ingest(Map.of("input_cost_per_token", 2.0e-7));
        assertThat(rows).noneMatch(row -> "batch".equals(row.tier()));
    }
}
