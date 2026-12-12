package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.util.ArrayList;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.function.Function;
import java.util.stream.Collectors;

import org.springframework.dao.DataIntegrityViolationException;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.audit.PermissionAuditContext;
import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.common.ConflictException;
import de.tum.cit.aet.logos.logoswebservice.common.NotFoundException;
import de.tum.cit.aet.logos.logoswebservice.configuration.ModelNames;
import de.tum.cit.aet.logos.logoswebservice.configuration.ModelProfileRatings;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.AddModelRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelCapabilitiesDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.UpdateModelRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.Model;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelAlias;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelCapabilities;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.AliasPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelAliasRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelCapabilitiesRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelWithPriceProjection;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.ApiKey;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.ApiKeyRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.ModelAccessProjection;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorModelHealthClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorNotificationService;

@Service
public class ModelService {

    private final ModelRepository modelRepository;
    private final ModelWeightService weightService;
    private final OrchestratorNotificationService orchestratorNotificationService;
    private final ModelCapabilitiesRepository modelCapabilitiesRepository;
    private final ModelAliasRepository modelAliasRepository;
    private final OrchestratorModelHealthClient orchestratorModelHealthClient;
    private final ApiKeyRepository apiKeyRepository;
    private final AliasPermissionRepository aliasPermissionRepository;
    private final AuditLogService auditLog;
    private final PermissionAuditContext permissionAudit;

    public ModelService(ModelRepository modelRepository, ModelWeightService weightService,
                        OrchestratorNotificationService orchestratorNotificationService,
                        ModelCapabilitiesRepository modelCapabilitiesRepository,
                        ModelAliasRepository modelAliasRepository,
                        OrchestratorModelHealthClient orchestratorModelHealthClient,
                        ApiKeyRepository apiKeyRepository,
                        AliasPermissionRepository aliasPermissionRepository,
                        AuditLogService auditLog, PermissionAuditContext permissionAudit) {
        this.permissionAudit = permissionAudit;
        this.aliasPermissionRepository = aliasPermissionRepository;
        this.auditLog = auditLog;
        this.modelRepository = modelRepository;
        this.weightService = weightService;
        this.orchestratorNotificationService = orchestratorNotificationService;
        this.modelCapabilitiesRepository = modelCapabilitiesRepository;
        this.modelAliasRepository = modelAliasRepository;
        this.orchestratorModelHealthClient = orchestratorModelHealthClient;
        this.apiKeyRepository = apiKeyRepository;
    }

    public List<Map<String, Object>> getModels(AuthContext auth) {
        // The catalog is ordered by platform-wide recency for all roles.
        // Only Logos admins receive the timestamps themselves.
        boolean includeLastUsed = isLogosAdmin(auth);
        List<ModelWithPriceProjection> projections = includeLastUsed
            ? modelRepository.findAllWithPricing()
            : modelRepository.findAllWithPricingForUser(auth.userId());
        return projections.stream().map(p -> toModelMap(p, includeLastUsed)).toList();
    }

    /**
     * Validates the given API key and resolves the set of model names it may access, exactly as the orchestrator
     * resolves them for requests: the key's own model permissions when it uses custom permissions, otherwise its
     * team's. Returns empty when the key is unknown or inactive.
     *
     * <p>
     * Split out from {@link #getModelHealthForAccessibleModels} — the DB-only half of what used to be one
     * {@code getModelHealth} method — so a caller doing its own rate limiting around authentication (see
     * {@code ModelController#getModelHealth}) can release that budget the moment the key is known valid, instead
     * of holding it through the slower orchestrator call below.
     */
    public Optional<Set<String>> resolveAccessibleModelsForApiKey(String keyValue) {
        ApiKey key = apiKeyRepository.findByKeyValueAndIsActiveTrue(keyValue).orElse(null);
        if (key == null) {
            return Optional.empty();
        }
        Set<String> accessibleModels;
        if (Boolean.TRUE.equals(key.getUseCustomPermissions())) {
            accessibleModels = apiKeyRepository.findAccessibleModelsByKey(key.getId()).stream()
                .map(ModelAccessProjection::getModelName)
                .collect(Collectors.toSet());
        } else if (key.getTeamId() != null) {
            accessibleModels = apiKeyRepository.findAccessibleModelsByTeam(key.getTeamId()).stream()
                .map(ModelAccessProjection::getModelName)
                .collect(Collectors.toSet());
        } else {
            accessibleModels = Set.of();
        }
        return Optional.of(accessibleModels);
    }

    /**
     * Current health of every model in {@code accessibleModels}, as computed live by the orchestrator from its
     * worker registry. Applications use this to check before sending traffic whether a model has a
     * healthy/available deployment right now.
     */
    public Map<String, Object> getModelHealthForAccessibleModels(Set<String> accessibleModels) {
        List<Map<String, Object>> visible = orchestratorModelHealthClient.getModelHealth().stream()
            .filter(entry -> accessibleModels.contains(entry.get("name")))
            .toList();
        return Map.of("models", visible);
    }

    @Transactional
    public Map<String, Object> addModel(AddModelRequestDTO req) {
        ModelNames.rejectControlCharacters(req.name());
        lockModelAliasNamespace();
        Model model = new Model();
        model.setName(req.name());
        model.setTags(req.tags() != null ? req.tags() : "");
        model.setDescription(req.description() != null ? req.description() : "");
        model.setWeightLatency(0);
        model.setWeightAccuracy(0);
        model.setWeightCost(0);
        model.setWeightQuality(0);
        ensureNameDoesNotCollideWithAlias(req.name());
        ensureNameIsUniqueAcrossModels(req.name(), null);
        model = modelRepository.save(model);
        saveAliases(model.getId(), req.aliases());
        weightService.rebalanceAfterAdd(
            model.getId(),
            req.worseLatencyId(), req.worseAccuracyId(),
            req.worseCostId(), req.worseQualityId()
        );
        orchestratorNotificationService.notifyRefresh(true);
        return Map.of("result", "Created Model", "model_id", model.getId());
    }

    @Transactional
    public Map<String, Object> updateModelInfo(UpdateModelRequestDTO req) {
        ModelNames.rejectControlCharacters(req.name());
        lockModelAliasNamespace();
        Model model = modelRepository.findById(req.modelId())
            .orElseThrow(() -> new IllegalArgumentException("Model not found: " + req.modelId()));
        if (req.name() != null) model.setName(req.name());
        if (req.description() != null) model.setDescription(req.description());
        if (req.tags() != null) model.setTags(req.tags());
        if (req.weightLatency() != null) model.setWeightLatency(req.weightLatency());
        if (req.weightAccuracy() != null) model.setWeightAccuracy(req.weightAccuracy());
        if (req.weightCost() != null) model.setWeightCost(req.weightCost());
        if (req.weightQuality() != null) model.setWeightQuality(req.weightQuality());
        if (req.profileRatings() != null) {
            model.setProfileRatings(ModelProfileRatings.normalize(req.profileRatings()));
        }
        if (Boolean.TRUE.equals(req.recommendedDefault())) {
            // Clear the other model before this one is flushed: the partial
            // unique index allows one flagged model at a time. The alias
            // namespace lock above serializes concurrent model edits.
            modelRepository.clearRecommendedDefaultExcept(model.getId());
            model.setRecommendedDefault(true);
        } else if (Boolean.FALSE.equals(req.recommendedDefault())) {
            model.setRecommendedDefault(false);
        }
        ensureNameDoesNotCollideWithAlias(req.name());
        ensureNameIsUniqueAcrossModels(req.name(), req.modelId());
        modelRepository.save(model);
        if (req.moveAliases() != null) {
            for (String raw : req.moveAliases()) {
                String requested = requireAliasName(raw, false);
                if (!requested.isEmpty()) {
                    applyAliasMove(requested, model);
                }
            }
        }
        saveAliases(model.getId(), req.aliases());
        orchestratorNotificationService.notifyRefresh(true);
        return Map.of("result", "Model updated");
    }

    /**
     * Moves an alias to another model in one transaction. The alias row is
     * updated in place, so it keeps its id and its team and key grants, and
     * a request never sees a moment in which the alias does not resolve.
     * Runs under the namespace lock and keeps the collision rules of
     * {@link #saveAliases}: the alias stays unique and must not equal a
     * model name. Moving an alias to the model that carries it is a no-op.
     */
    @Transactional
    public Map<String, Object> moveAlias(String aliasName, Integer modelId) {
        String requested = requireAliasName(aliasName, true);
        if (modelId == null) {
            throw new IllegalArgumentException("model_id is required");
        }
        lockModelAliasNamespace();
        Model target = modelRepository.findById(modelId)
            .orElseThrow(() -> new NotFoundException("Model not found: " + modelId));
        AliasMove move = applyAliasMove(requested, target);
        if (move.moved()) {
            orchestratorNotificationService.notifyRefresh(true);
        }
        Map<String, Object> result = new LinkedHashMap<>();
        result.put("result", "Alias moved");
        result.put("alias_id", move.aliasId());
        result.put("from_model_id", move.fromModelId());
        result.put("model_id", target.getId());
        return result;
    }

    private record AliasMove(int aliasId, int fromModelId, boolean moved) {}

    private static String requireAliasName(String aliasName, boolean required) {
        ModelNames.rejectControlCharacters(aliasName);
        String requested = aliasName == null ? "" : aliasName.trim();
        if (required && requested.isEmpty()) {
            throw new IllegalArgumentException("alias is required");
        }
        return requested;
    }

    /**
     * Points an existing alias at {@code target} and records the move in the
     * settings audit log. The caller holds the namespace lock and owns the
     * transaction, so a later failure in the same transaction undoes the move.
     */
    private AliasMove applyAliasMove(String requested, Model target) {
        ModelAlias alias = modelAliasRepository.findByAliasIgnoreCase(requested)
            .orElseThrow(() -> new NotFoundException("Alias not found: " + requested));
        if (modelRepository.existsByNameIgnoreCase(alias.getAlias())) {
            throw new IllegalArgumentException(
                "Alias '" + alias.getAlias() + "' collides with an existing model name");
        }
        int fromModelId = alias.getModelId();
        if (fromModelId == target.getId()) {
            return new AliasMove(alias.getId(), fromModelId, false);
        }
        String fromModelName = modelRepository.findById(fromModelId).map(Model::getName).orElse(null);
        alias.setModelId(target.getId());
        modelAliasRepository.saveAndFlush(alias);
        Map<String, Object> before = new LinkedHashMap<>();
        before.put("alias", alias.getAlias());
        before.put("model_id", fromModelId);
        before.put("model_name", fromModelName);
        Map<String, Object> after = new LinkedHashMap<>(before);
        after.put("model_id", target.getId());
        after.put("model_name", target.getName());
        auditLog.recordAliasMove(alias.getId(), before, after);
        return new AliasMove(alias.getId(), fromModelId, true);
    }

    /** Every alias with its current model and the number of team and API key grants on it. */
    public List<Map<String, Object>> listAliasesWithGrants() {
        return aliasPermissionRepository.findAliasesWithGrantCounts().stream().map(row -> {
            Map<String, Object> alias = new LinkedHashMap<>();
            alias.put("id", row.getAliasId());
            alias.put("alias", row.getAlias());
            alias.put("model_id", row.getModelId());
            alias.put("model_name", row.getModelName());
            alias.put("team_grants", row.getTeamGrants());
            alias.put("key_grants", row.getKeyGrants());
            return alias;
        }).toList();
    }

    @Transactional
    public Map<String, Object> deleteModel(Integer id) {
        Model model = modelRepository.findById(id)
            .orElseThrow(() -> new IllegalArgumentException("Model not found: " + id));
        String name = model.getName();
        permissionAudit.withCause("direct", () -> weightService.rebalanceAfterDelete(id));
        orchestratorNotificationService.notifyRefresh(true);
        // The nodes know the model by name, apart from the catalog: they drop it only when told.
        orchestratorNotificationService.notifyModelDeleted(name);
        return Map.of("result", "Deleted Model");
    }

    public Optional<Map<String, Object>> getModelForUser(Integer id, AuthContext auth) {
        if (!isLogosAdmin(auth) && (auth.userId() == null || !modelRepository.isModelAccessibleToUser(auth.userId(), id))) {
            return Optional.empty();
        }
        return getModel(id);
    }

    public Optional<Map<String, Object>> getModel(Integer id) {
        return modelRepository.findById(id).map(m -> {
            Map<String, Object> map = new LinkedHashMap<>();
            map.put("id", m.getId());
            map.put("name", m.getName() != null ? m.getName() : "Model " + m.getId());
            map.put("weight_latency", m.getWeightLatency());
            map.put("weight_accuracy", m.getWeightAccuracy());
            map.put("weight_cost", m.getWeightCost());
            map.put("weight_quality", m.getWeightQuality());
            map.put("profile_ratings", m.getProfileRatings() != null ? m.getProfileRatings() : Map.of());
            map.put("tags", m.getTags());
            map.put("aliases", listAliases(m.getId()));
            map.put("recommended_default", m.isRecommendedDefault());
            map.put("description", m.getDescription());
            return map;
        });
    }

    @Transactional
    public Map<String, Object> updateModelWeight(int id, String category, int feedback) {
        if (!modelRepository.existsById(id)) {
            throw new IllegalArgumentException("Model not found: " + id);
        }
        weightService.rebalanceAfterFeedback(id, category, feedback);
        return Map.of("result", "Updated Model");
    }

    public Map<String, Object> getGeneralModelStats() {
        return Map.of("totalModels", modelRepository.count());
    }

    /** Sorted alias names of a model, for the single-model endpoint. */
    public List<String> listAliases(Integer modelId) {
        return modelAliasRepository.findByModelId(modelId)
            .stream()
            .map(ModelAlias::getAlias)
            .sorted()
            .toList();
    }

    /**
     * Rejects a model name that collides case-insensitively with an existing
     * alias. Name and alias matching is case-insensitive at the request
     * boundary and the resolver matches a canonical name before it ever
     * consults aliases, so a model created or renamed to an existing alias
     * would silently shadow the model that alias points at — the mirror image
     * of the alias-collides-with-model-name check in {@link #saveAliases}.
     * A null/empty name (e.g. an update that does not change the name) is a
     * no-op.
     */
    /**
     * Serializes mutations of the shared model-name/alias namespace.
     * {@link #addModel} and {@link #updateModelInfo} each perform cross-table
     * checks before their inserts (model name vs. existing alias, alias vs.
     * existing model name, alias vs. alias of another model), but those checks
     * take no locks on the rows they read. Under READ COMMITTED two concurrent
     * requests can therefore pass both checks and commit conflicting rows
     * (e.g. a model created while another request assigns the same name as an
     * alias), which would make case-insensitive resolution ambiguous. The
     * transaction-scoped advisory lock makes a second request wait until the
     * first one commits; its checks then see the committed row and reject it.
     * The lock is released automatically when the surrounding transaction ends.
     */
    private void lockModelAliasNamespace() {
        modelAliasRepository.lockModelAliasNamespace(
            ModelAliasRepository.MODEL_ALIAS_NAMESPACE_LOCK_KEY);
    }

    private void ensureNameDoesNotCollideWithAlias(String name) {
        if (name == null || name.trim().isEmpty()) {
            return;
        }
        if (modelAliasRepository.existsByAliasIgnoreCase(name)) {
            throw new IllegalArgumentException(
                "Model name '" + name + "' collides with an existing model alias");
        }
    }

    /**
     * Rejects a model name that equals the name of a different model,
     * case-insensitively. Name matching at the request boundary is
     * case-insensitive, so two models that differ only in capitalization
     * spell the same identifier; the resolver treats such rows as ambiguous
     * and 404s every request for either spelling, so the duplicate must be
     * refused at write time. ``selfId`` exempts the model being updated from
     * matching its own (possibly re-cased) name. Runs under the namespace
     * lock held by {@link #addModel}/{@link #updateModelInfo}, so the check
     * and the insert are serialized.
     */
    private void ensureNameIsUniqueAcrossModels(String name, Integer selfId) {
        if (name == null || name.trim().isEmpty()) {
            return;
        }
        for (Model model : modelRepository.findByNameIgnoreCase(name)) {
            if (!model.getId().equals(selfId)) {
                throw new IllegalArgumentException(
                    "A model named '" + model.getName() + "' already exists");
            }
        }
    }

    /**
     * Replaces the aliases of the given model with the supplied list.
     * A null list leaves the aliases unchanged; an empty list removes them all.
     *
     * Aliases are trimmed and de-duplicated case-insensitively. They must not
     * contain the comma that joins them in list responses, and they must not
     * collide case-insensitively with any model name or with an alias of
     * another model — model-name and alias matching is case-insensitive at
     * the request boundary, so either collision would resolve ambiguously.
     */
    private void saveAliases(Integer modelId, List<String> aliases) {
        if (aliases == null) {
            return;
        }
        permissionAudit.withCause("direct", () -> replaceAliases(modelId, aliases));
    }

    private void replaceAliases(Integer modelId, List<String> aliases) {
        List<String> normalized = new ArrayList<>();
        Set<String> seen = new HashSet<>();
        for (String raw : aliases) {
            ModelNames.rejectControlCharacters(raw);
            String alias = raw == null ? "" : raw.trim();
            if (alias.isEmpty()) {
                continue;
            }
            if (alias.contains(",")) {
                throw new IllegalArgumentException("Alias '" + alias + "' must not contain a comma");
            }
            if (seen.add(alias.toLowerCase(Locale.ROOT))) {
                normalized.add(alias);
            }
        }

        List<ModelAlias> existing = modelAliasRepository.findByModelId(modelId);
        Set<String> existingLower = existing.stream()
            .map(a -> a.getAlias().toLowerCase(Locale.ROOT))
            .collect(Collectors.toSet());
        for (String alias : normalized) {
            String lower = alias.toLowerCase(Locale.ROOT);
            if (!existingLower.contains(lower) && modelAliasRepository.existsByAliasIgnoreCase(alias)) {
                throw new IllegalArgumentException("Alias '" + alias + "' is already assigned to another model");
            }
            if (modelRepository.existsByNameIgnoreCase(alias)) {
                throw new IllegalArgumentException("Alias '" + alias + "' collides with an existing model name");
            }
        }

        for (ModelAlias stored : existing) {
            if (!seen.contains(stored.getAlias().toLowerCase(Locale.ROOT))) {
                modelAliasRepository.delete(stored);
            }
        }
        try {
            for (String alias : normalized) {
                if (!existingLower.contains(alias.toLowerCase(Locale.ROOT))) {
                    ModelAlias stored = new ModelAlias();
                    stored.setModelId(modelId);
                    stored.setAlias(alias);
                    modelAliasRepository.save(stored);
                }
            }
        } catch (DataIntegrityViolationException e) {
            // A concurrent assignment passed the case-insensitive duplicate
            // check before this transaction reached the insert and won the
            // race on the unique index. Surface it as a conflict the client
            // can retry instead of an opaque 500.
            throw new ConflictException(
                "Alias assignment conflicted with a concurrent request; retry the request");
        }
    }

    private static boolean isLogosAdmin(AuthContext auth) {
        return Role.LOGOS_ADMIN.matches(auth.role());
    }

    private static Map<String, Object> toModelMap(ModelWithPriceProjection p, boolean includeLastUsed) {
        Map<String, Object> m = new LinkedHashMap<>();
        int id = p.getId();
        String name = p.getName();
        m.put("id", id);
        m.put("name", name != null ? name : "Model " + id);
        m.put("weight_latency", p.getWeightLatency());
        m.put("weight_accuracy", p.getWeightAccuracy());
        m.put("weight_cost", p.getWeightCost());
        m.put("weight_quality", p.getWeightQuality());
        m.put("profile_ratings", parseProfileRatings(p.getProfileRatingsJson()));
        m.put("tags", p.getTags());
        m.put("aliases", p.getAliases());
        m.put("recommended_default", Boolean.TRUE.equals(p.getRecommendedDefault()));
        m.put("description", p.getDescription());
        m.put("input_usd_per_million", p.getInputUsdPerMillion());
        m.put("output_usd_per_million", p.getOutputUsdPerMillion());
        if (includeLastUsed) {
            m.put("last_used_at", p.getLastUsedAt() != null ? p.getLastUsedAt().toString() : null);
        }
        return m;
    }

    public Optional<ModelCapabilitiesDTO> getModelCapabilities(Integer modelId) {
        return modelCapabilitiesRepository.findByModelId(modelId)
            .map(ModelService::toModelCapabilitiesDTO);
    }

    public Map<Integer, ModelCapabilitiesDTO> getModelCapabilities(List<Integer> modelIds) {
        return modelCapabilitiesRepository.findByModelIdIn(modelIds)
            .stream()
            .map(ModelService::toModelCapabilitiesDTO)
            .collect(Collectors.toMap(
                ModelCapabilitiesDTO::modelId,
                Function.identity()
            ));
    }

    private static ModelCapabilitiesDTO toModelCapabilitiesDTO(ModelCapabilities capabilities) {
        return new ModelCapabilitiesDTO(
            capabilities.getModelId(),
            capabilities.getSupportsFunctionCalling(),
            capabilities.getSupportsVision(),
            capabilities.getSupportsReasoning()
        );
    }

    @SuppressWarnings("unchecked")
    private static Map<String, Integer> parseProfileRatings(String json) {
        if (json == null || json.isBlank() || "{}".equals(json.trim())) {
            return Map.of();
        }
        try {
            Map<?, ?> raw = new ObjectMapper().readValue(json, Map.class);
            return ModelProfileRatings.normalize(raw);
        }
        catch (Exception e) {
            return Map.of();
        }
    }
}
