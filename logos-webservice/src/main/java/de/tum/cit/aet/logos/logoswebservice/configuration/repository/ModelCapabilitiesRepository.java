package de.tum.cit.aet.logos.logoswebservice.configuration.repository;

import java.util.List;
import java.util.Optional;

import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelCapabilities;

public interface ModelCapabilitiesRepository extends JpaRepository<ModelCapabilities, Integer> {
    Optional<ModelCapabilities> findByModelId(Integer modelId);
    List<ModelCapabilities> findByModelIdIn(List<Integer> modelIds);

    // Multiple webservice instances can discover the same model before either commits.
    @Modifying
    @Query(value = """
        INSERT INTO model_capabilities AS mc
            (model_id, supports_function_calling, supports_vision, supports_reasoning, max_input_tokens)
        VALUES (:modelId, :functionCalling, :vision, :reasoning, :maxInputTokens)
        ON CONFLICT (model_id) DO UPDATE SET
            supports_function_calling = EXCLUDED.supports_function_calling,
            supports_vision = EXCLUDED.supports_vision,
            supports_reasoning = EXCLUDED.supports_reasoning,
            max_input_tokens = EXCLUDED.max_input_tokens
        WHERE (mc.supports_function_calling, mc.supports_vision, mc.supports_reasoning, mc.max_input_tokens)
            IS DISTINCT FROM (EXCLUDED.supports_function_calling, EXCLUDED.supports_vision,
                              EXCLUDED.supports_reasoning, EXCLUDED.max_input_tokens)
        """, nativeQuery = true)
    void upsert(@Param("modelId") int modelId,
                @Param("functionCalling") boolean functionCalling,
                @Param("vision") boolean vision,
                @Param("reasoning") boolean reasoning,
                @Param("maxInputTokens") Integer maxInputTokens);
}
