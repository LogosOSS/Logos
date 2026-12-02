package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.security.SecureRandom;
import java.util.Base64;
import java.util.Collections;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;

import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.common.ConflictException;
import de.tum.cit.aet.logos.logoswebservice.common.ForbiddenException;
import de.tum.cit.aet.logos.logoswebservice.common.NotFoundException;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.AddProviderRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ConnectModelProviderRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.DisconnectModelProviderRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.UpdateProviderRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.CloudProviderType;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelProvider;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.Provider;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ProviderType;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ThresholdLevel;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ProviderModelProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ProviderProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorNotificationService;

@Service
public class ProviderService {

    // Mirrors the Postgres enum threshold_enum (liquibase 000 + 024) and
    // ThresholdLevel in this package — keep in sync.
    private static final Set<String> VALID_PRIVACY_LEVELS = Set.of(
        "LOCAL", "CLOUD_IN_EU_BY_EU_PROVIDER",
        "CLOUD_IN_EU_BY_US_PROVIDER", "CLOUD_NOT_IN_EU_BY_US_PROVIDER",
        "THIRD_PARTY_HARDWARE"
    );

    private final ProviderRepository providerRepository;
    private final ModelProviderRepository modelProviderRepository;
    private final OrchestratorNotificationService orchestratorNotificationService;
    private final JdbcTemplate jdbc;
    private final AuditLogService auditLog;

    public ProviderService(ProviderRepository providerRepository,
                           ModelProviderRepository modelProviderRepository,
                           OrchestratorNotificationService orchestratorNotificationService,
                           JdbcTemplate jdbc,
                           AuditLogService auditLog) {
        this.providerRepository = providerRepository;
        this.modelProviderRepository = modelProviderRepository;
        this.orchestratorNotificationService = orchestratorNotificationService;
        this.jdbc = jdbc;
        this.auditLog = auditLog;
    }

    /** What the audit trail keeps of a provider: never the API key, only whether it was replaced. */
    private static Map<String, Object> providerSnapshot(Provider p, boolean apiKeyChanged) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("name", p.getName());
        m.put("base_url", p.getBaseUrl());
        m.put("provider_type", p.getProviderType() == null ? null : p.getProviderType().name());
        m.put("cloud_provider_type", p.getCloudProviderType() == null ? null : p.getCloudProviderType().name());
        m.put("eu_processing_verified", p.isEuProcessingVerified());
        m.put("reserved", p.isReserved());
        m.put("privacy_level", p.getPrivacyLevel() == null ? null : p.getPrivacyLevel().name());
        if (apiKeyChanged) {
            m.put("api_key_replaced", true);
        }
        return m;
    }

    public List<Map<String, Object>> getProviders(AuthContext auth) {
        boolean admin = Role.LOGOS_ADMIN.matches(auth.role());
        List<ProviderProjection> projections = admin
            ? providerRepository.findAllForAdmin()
            : providerRepository.findAllForUser(auth.userId());
        return projections.stream().map(p -> toProviderMap(p, admin)).toList();
    }

    @Transactional
    public void setCloudProviderOrder(List<Integer> expectedIds, List<Integer> orderedIds) {
        if (expectedIds == null || orderedIds == null || orderedIds.stream().anyMatch(Objects::isNull)
                || expectedIds.size() != orderedIds.size()
                || new HashSet<>(orderedIds).size() != orderedIds.size()
                || !new HashSet<>(orderedIds).equals(new HashSet<>(expectedIds))) {
            throw new IllegalArgumentException("The new order must contain each expected cloud provider once.");
        }
        // Concurrent inserts, deletes, type changes and reorder requests must agree on membership.
        // Wait for row-locking editors before acquiring the table lock. Plain gateway reads can continue.
        jdbc.execute("LOCK TABLE providers IN EXCLUSIVE MODE");
        List<Integer> current = jdbc.queryForList(
            "SELECT id FROM providers WHERE provider_type = 'cloud' ORDER BY cloud_routing_position", Integer.class);
        if (!expectedIds.equals(current)) {
            throw new ConflictException("The cloud provider list changed. Reload the list and try again.");
        }
        if (current.equals(orderedIds)) return;

        jdbc.update(connection -> {
            var statement = connection.prepareStatement("""
                UPDATE providers p SET cloud_routing_position = ordered.position
                FROM unnest(?::integer[]) WITH ORDINALITY AS ordered(id, position)
                WHERE p.id = ordered.id AND p.cloud_routing_position <> ordered.position
                """);
            statement.setArray(1, connection.createArrayOf("integer", orderedIds.toArray()));
            return statement;
        });
        auditLog.record("provider.routing_order_updated", "provider", null, null,
            Map.of("provider_ids", current), Map.of("provider_ids", orderedIds));
    }

    @Transactional
    public Map<String, Object> addProvider(AddProviderRequestDTO req) {
        if (req.privacyLevel() == null || !VALID_PRIVACY_LEVELS.contains(req.privacyLevel())) {
            throw new IllegalArgumentException("privacy_level is required and must be one of " + VALID_PRIVACY_LEVELS);
        }
        ProviderType providerType = parseProviderType(req.providerType());

        Provider p = new Provider();
        p.setName(req.providerName());
        p.setBaseUrl(normalizeBaseUrl(req.baseUrl()));
        p.setAuthName(req.authName() != null ? req.authName() : "");
        p.setAuthFormat(req.authFormat() != null ? req.authFormat() : "");
        p.setProviderType(providerType);
        p.setCloudProviderType(parseCloudProviderType(req.cloudProviderType()));
        p.setPrivacyLevel(ThresholdLevel.valueOf(req.privacyLevel()));
        p.setEuProcessingVerified(Boolean.TRUE.equals(req.euProcessingVerified()));
        p.setReserved(reservedSetting(providerType, req.reserved(), false));

        p.setApiKey(req.apiKey() == null || req.apiKey().isBlank() ? null : req.apiKey());

        p = providerRepository.save(p);
        auditLog.record("provider.created", "provider", p.getId(), null, Map.of(), providerSnapshot(p, false));
        // A cloud provider is created empty: its models come from the orchestrator's
        // /v1/models scrape. Ask for that pass now instead of leaving the operator
        // looking at an empty list until the next interval tick.
        orchestratorNotificationService.notifyRefresh(false, providerType == ProviderType.cloud);

        return Map.of("result", "Created Provider.", "provider-id", p.getId());
    }

    @Transactional
    public Map<String, String> rotateWorkerKey(int providerId) {
        Provider provider = providerRepository.findForUpdate(providerId)
            .orElseThrow(() -> new NotFoundException("Provider not found"));
        if (provider.getProviderType() != ProviderType.logosnode) {
            throw new IllegalArgumentException("Select a worker node to rotate its key.");
        }
        String replacement = generateApiKey();
        provider.setApiKey(replacement);
        auditLog.record("provider.updated", "provider", providerId, null,
            providerSnapshot(provider, false), providerSnapshot(provider, true));
        return Map.of("api_key", replacement);
    }

    @Transactional
    public Map<String, String> replaceCloudKey(int providerId, Integer modelId, String key, boolean clear) {
        if (clear && key != null) throw new IllegalArgumentException("A clear request cannot include a key.");
        if (!clear && (key == null || key.isBlank())) throw new IllegalArgumentException("A replacement key is required.");
        Provider provider = providerRepository.findForUpdate(providerId)
            .orElseThrow(() -> new NotFoundException("Provider not found"));
        if (provider.getProviderType() != ProviderType.cloud) {
            throw new IllegalArgumentException("Select a cloud provider to replace its key.");
        }
        if (modelId == null) {
            provider.setApiKey(key);
            auditLog.record("provider.updated", "provider", providerId, null,
                providerSnapshot(provider, false), providerSnapshot(provider, true));
        } else {
            ModelProvider connection = modelProviderRepository.findByModelIdAndProviderId(modelId, providerId)
                .orElseThrow(() -> new NotFoundException("Connection not found"));
            connection.setApiKey(key);
            auditLog.record("model_provider.updated", "model_provider", connection.getId(), null,
                Map.of(), Map.of("api_key_replaced", true));
        }
        orchestratorNotificationService.notifyRefresh(false, modelId == null);
        return Collections.singletonMap("api_key_hint", keyHint(key));
    }

    @Transactional
    public Map<String, Object> updateProvider(UpdateProviderRequestDTO req) {
        Provider p = providerRepository.findForUpdate(req.providerId())
            .orElseThrow(() -> new IllegalArgumentException("Provider not found: " + req.providerId()));
        Map<String, Object> before = providerSnapshot(p, false);
        ProviderType newType = req.providerType() == null ? p.getProviderType() : parseProviderType(req.providerType());
        boolean replaceKey = req.apiKey() != null && !req.apiKey().isBlank();
        String previousUrl = p.getBaseUrl();
        var previousCloudType = p.getCloudProviderType();
        var previousPrivacy = p.getPrivacyLevel();
        boolean typeChanged = newType != p.getProviderType();
        boolean apiKeyChanged = typeChanged || (replaceKey && !req.apiKey().equals(p.getApiKey()));
        if (req.providerName() != null) p.setName(req.providerName());
        if (req.baseUrl() != null) p.setBaseUrl(normalizeBaseUrl(req.baseUrl()));
        if (replaceKey) {
            p.setApiKey(req.apiKey());
        } else if (typeChanged) {
            p.setApiKey(null);
        }
        if (req.authName() != null) p.setAuthName(req.authName());
        if (req.authFormat() != null) p.setAuthFormat(req.authFormat());
        p.setProviderType(newType);
        p.setReserved(reservedSetting(newType, req.reserved(), p.isReserved()));
        if (req.cloudProviderType() != null) p.setCloudProviderType(parseCloudProviderType(req.cloudProviderType()));
        if (req.privacyLevel() != null) {
            if (!VALID_PRIVACY_LEVELS.contains(req.privacyLevel())) {
                throw new IllegalArgumentException("Invalid privacy_level");
            }
            p.setPrivacyLevel(ThresholdLevel.valueOf(req.privacyLevel()));
        }
        if (req.euProcessingVerified() != null) {
            p.setEuProcessingVerified(req.euProcessingVerified());
        } else if (typeChanged || !java.util.Objects.equals(previousUrl, p.getBaseUrl())
                || previousCloudType != p.getCloudProviderType() || previousPrivacy != p.getPrivacyLevel()) {
            p.setEuProcessingVerified(false);
        }
        providerRepository.save(p);
        auditLog.record("provider.updated", "provider", p.getId(), null, before, providerSnapshot(p, apiKeyChanged));
        // Base URL, key and cloud type all change what the upstream lists, so a
        // cloud provider is re-scraped on every edit.
        orchestratorNotificationService.notifyRefresh(false, p.getProviderType() == ProviderType.cloud);
        return Map.of("result", "Updated Provider.");
    }

    @Transactional
    public Map<String, Object> deleteProvider(Integer providerId) {
        if (!providerRepository.existsById(providerId)) {
            throw new IllegalArgumentException("Provider not found: " + providerId);
        }
        // Lock the provider row before checking: inserting a batch_object
        // takes a FOR KEY SHARE lock on the referenced row, so no concurrent
        // registration can commit while the count and the delete run.
        // Without it, a creation could land an unsettled batch between the
        // count and the delete, and the cascade would erase its row while
        // the upstream job keeps running.
        jdbc.queryForObject("SELECT id FROM providers WHERE id = ? FOR UPDATE", Long.class, providerId);
        // Deleting the provider cascades its batch_objects rows away. For a
        // batch that still runs upstream — or finished there without its
        // usage being booked yet — that would leave the job unreachable and
        // its spend unbillable, so the deletion waits for it. Settled
        // records are safe to cascade: the job is terminal and metered.
        Long unsettled = jdbc.queryForObject(
            "SELECT count(*) FROM batch_objects WHERE kind = 'batch' AND provider_id = ? AND settled_at IS NULL",
            Long.class, providerId);
        if (unsettled != null && unsettled > 0) {
            throw new ConflictException(
                "Provider " + providerId + " still has " + unsettled
                    + " batch(es) running or not yet settled; they must finish and be metered "
                    + "before the provider can be deleted.");
        }
        Provider doomed = providerRepository.findById(providerId).orElse(null);
        providerRepository.deleteById(providerId);
        // Cascades the provider's team budget overrides away, so the deletion is part of the budget trail.
        if (doomed != null) {
            auditLog.record("provider.deleted", "provider", providerId, null, providerSnapshot(doomed, false), Map.of());
        }
        orchestratorNotificationService.notifyRefresh(false);
        return Map.of("result", "Deleted Provider.");
    }

    @Transactional
    public Map<String, Object> connectModelProvider(ConnectModelProviderRequestDTO req) {
        ModelProvider mp = modelProviderRepository
            .findByModelIdAndProviderId(req.modelId(), req.providerId())
            .orElseGet(() -> {
                ModelProvider n = new ModelProvider();
                n.setModelId(req.modelId());
                n.setProviderId(req.providerId());
                return n;
            });
        if (req.apiKey() != null) mp.setApiKey(req.apiKey());
        mp.setEndpoint(req.endpoint());
        mp = modelProviderRepository.save(mp);
        orchestratorNotificationService.notifyRefresh(false);
        return Map.of("result", "Connected Model to Provider. ID: " + mp.getId() + ".");
    }

    @Transactional
    public Map<String, Object> disconnectModelProvider(DisconnectModelProviderRequestDTO req) {
        if (modelProviderRepository.findByModelIdAndProviderId(req.modelId(), req.providerId()).isEmpty()) {
            throw new IllegalArgumentException("Connection not found.");
        }
        modelProviderRepository.deleteByModelIdAndProviderId(req.modelId(), req.providerId());
        orchestratorNotificationService.notifyRefresh(false);
        return Map.of("result", "Disconnected model from provider.");
    }

    /**
     * Trigger an immediate cloud model sync in the orchestrator: every cloud
     * provider's {@code /v1/models} listing is re-read now instead of at the
     * next 15-minute interval. The pass is scheduled on the orchestrator and
     * writes the resulting models and links itself, so nothing is stored here.
     * Not transactional — there is no write to defer the notification past,
     * which is exactly what lets the pass start at once.
     *
     * <p>Unlike the provider mutations, this waits for the orchestrator to
     * accept the refresh and reports the outcome: an operator who pressed
     * refresh must not be told "triggered" when the pass never started. The
     * fire-and-forget path would swallow exactly that failure.
     */
    public Map<String, Object> refreshModels() {
        if (!orchestratorNotificationService.sendRefreshSync(false, true)) {
            throw new IllegalStateException(
                "The orchestrator could not be reached; the model refresh was not triggered.");
        }
        return Map.of("result", "Model refresh triggered.");
    }

    public List<Map<String, Object>> getProviderModels(Integer providerId, AuthContext auth) {
        boolean admin = Role.LOGOS_ADMIN.matches(auth.role());
        if (!admin && (auth.userId() == null
                || !providerRepository.isAccessibleToUser(providerId, auth.userId()))) {
            throw new ForbiddenException("Provider access required");
        }
        List<ProviderModelProjection> projections = admin
            ? modelProviderRepository.findModelsForProviderWithCredentials(providerId)
            : modelProviderRepository.findModelsForProvider(providerId);
        return projections.stream()
            .map(p -> {
                Map<String, Object> m = new LinkedHashMap<>();
                m.put("model_id", p.getModelId());
                m.put("model_name", p.getModelName());
                m.put("endpoint", p.getEndpoint() != null ? p.getEndpoint() : "");
                m.put("batch_support", p.getBatchSupport() != null ? p.getBatchSupport() : "unknown");
                m.put("batch_deployment", p.getBatchDeployment());
                m.put("batch_detail", p.getBatchDetail());
                m.put("batch_source", p.getBatchSource());
                m.put("batch_checked_at", p.getBatchCheckedAt() != null ? p.getBatchCheckedAt().toString() : null);
                if (admin) {
                    m.put("api_key_hint", keyHint(p.getApiKey()));
                }
                return m;
            })
            .toList();
    }

    public Map<String, Object> getGeneralProviderStats() {
        return Map.of("totalProviders", providerRepository.count());
    }

    private static String keyHint(String key) {
        if (key == null || key.isEmpty()) return null;
        int length = key.codePointCount(0, key.length());
        return length <= 3 ? "••••" : "••••" + key.substring(key.offsetByCodePoints(0, length - 3));
    }

    private static String normalizeBaseUrl(String raw) {
        return raw == null || raw.isBlank() ? null : raw;
    }

    // Shared across calls — mirrors ApiKeyFactory's static SecureRandom.
    private static final SecureRandom SECURE_RANDOM = new SecureRandom();
    private static final Base64.Encoder API_KEY_ENCODER = Base64.getUrlEncoder().withoutPadding();

    /**
     * Generate a URL-safe random API key. Matches the orchestrator's
     * {@code secrets.token_urlsafe(48)} (48 random bytes, base64url, no
     * padding) so a key minted here is interchangeable with one minted by the
     * {@code logosnode_register} bootstrap endpoint.
     */
    private static String generateApiKey() {
        byte[] bytes = new byte[48];
        SECURE_RANDOM.nextBytes(bytes);
        return API_KEY_ENCODER.encodeToString(bytes);
    }

    private static ProviderType parseProviderType(String raw) {
        if (raw == null) return ProviderType.logosnode;
        String normalized = raw.toLowerCase();
        if ("ollama".equals(normalized)) {
            throw new IllegalArgumentException(
                "provider_type 'ollama' is no longer supported: every worker lane runs vLLM. "
                + "Use 'logosnode' for worker-backed providers.");
        }
        if (List.of("node", "node_controller", "logos_worker_node").contains(normalized)) {
            return ProviderType.logosnode;
        }
        try { return ProviderType.valueOf(normalized); }
        catch (IllegalArgumentException e) { return ProviderType.logosnode; }
    }

    private static CloudProviderType parseCloudProviderType(String raw) {
        if (raw == null || raw.equalsIgnoreCase("none")) return null;
        try { return CloudProviderType.valueOf(raw.toLowerCase()); }
        catch (IllegalArgumentException e) { return null; }
    }

    private static boolean reservedSetting(ProviderType type, Boolean requested, boolean current) {
        if (type != ProviderType.logosnode) {
            if (Boolean.TRUE.equals(requested)) {
                throw new IllegalArgumentException("Only local worker providers can be reserved.");
            }
            return false;
        }
        return requested == null ? current : requested;
    }

    private static Map<String, Object> toProviderMap(ProviderProjection p, boolean admin) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("id", p.getId());
        m.put("name", p.getName());
        m.put("base_url", p.getBaseUrl());
        if (admin) {
            m.put("api_key_hint", keyHint(p.getApiKey()));
        }
        m.put("provider_type", p.getProviderType());
        m.put("cloud_provider_type", p.getCloudProviderType());
        m.put("privacy_level", p.getPrivacyLevel());
        m.put("eu_processing_verified", p.getEuProcessingVerified());
        m.put("reserved", p.getReserved());
        m.put("auth_name", p.getAuthName());
        m.put("auth_format", p.getAuthFormat());
        return m;
    }
}
