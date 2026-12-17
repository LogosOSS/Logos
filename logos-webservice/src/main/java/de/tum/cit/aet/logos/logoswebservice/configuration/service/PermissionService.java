package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.function.Function;
import java.util.function.ToIntFunction;

import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.audit.PermissionAuditContext;
import de.tum.cit.aet.logos.logoswebservice.common.ForbiddenException;
import de.tum.cit.aet.logos.logoswebservice.common.NotFoundException;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ApiKeyModelPermission;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ApiKeyProviderPermission;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ProviderType;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TeamModelPermission;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TeamProviderPermission;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TeamProviderPermissionId;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.AliasPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ApiKeyModelPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ApiKeyProviderPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.PermissionCatalogProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamModelPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamProviderPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.ApiKeyRepository;

@Service
public class PermissionService {

    /**
     * Stable key space for per-team provider-permission mutation locks:
     * {@code TEAM_PROVIDER_PERMS_LOCK_BASE + teamId}, keeping the keys
     * disjoint from other advisory-lock namespaces.
     */
    private static final long TEAM_PROVIDER_PERMS_LOCK_BASE = 0x5445414D5045524DL; // "TEAMPERM"

    /**
     * Advisory-lock key serializing one team's provider-permission mutations.
     * All mutation paths (full-set PUT, atomic add/remove, cloud opt-in) acquire
     * {@code pg_advisory_xact_lock} with this key first, so under READ
     * COMMITTED a concurrent mutation cannot commit between another
     * mutation's targeted row write and its model-grant cascade.
     */
    public static long teamProviderPermsLockKey(int teamId) {
        return TEAM_PROVIDER_PERMS_LOCK_BASE + teamId;
    }

    /**
     * Stable key space for per-key permission mutation locks:
     * {@code API_KEY_PERMS_LOCK_BASE + keyId}, disjoint from
     * {@link #TEAM_PROVIDER_PERMS_LOCK_BASE}.
     */
    private static final long API_KEY_PERMS_LOCK_BASE = 0x4150494B50455200L; // "APIKPER"

    /**
     * Advisory-lock key serializing one API key's model and provider
     * permission mutations. Each replacement reads the current grants before
     * applying a delta, so concurrent replacements must share this lock.
     */
    public static long apiKeyPermsLockKey(int keyId) {
        return API_KEY_PERMS_LOCK_BASE + keyId;
    }

    private final ApiKeyModelPermissionRepository apiKeyModelRepo;
    private final ApiKeyProviderPermissionRepository apiKeyProviderRepo;
    private final TeamModelPermissionRepository teamModelRepo;
    private final TeamProviderPermissionRepository teamProviderRepo;
    private final ProviderRepository providerRepo;
    private final PermissionAuditContext audit;
    private final AuditLogService settingsAudit;
    private final ApiKeyRepository apiKeyRepository;
    private final AliasPermissionRepository aliasPermissionRepo;

    public PermissionService(ApiKeyModelPermissionRepository apiKeyModelRepo,
                             ApiKeyProviderPermissionRepository apiKeyProviderRepo,
                             TeamModelPermissionRepository teamModelRepo,
                             TeamProviderPermissionRepository teamProviderRepo,
                             ProviderRepository providerRepo,
                             PermissionAuditContext audit, AuditLogService settingsAudit,
                             ApiKeyRepository apiKeyRepository,
                             AliasPermissionRepository aliasPermissionRepo) {
        this.aliasPermissionRepo = aliasPermissionRepo;
        this.audit = audit;
        this.settingsAudit = settingsAudit;
        this.apiKeyRepository = apiKeyRepository;
        this.apiKeyModelRepo = apiKeyModelRepo;
        this.apiKeyProviderRepo = apiKeyProviderRepo;
        this.teamModelRepo = teamModelRepo;
        this.teamProviderRepo = teamProviderRepo;
        this.providerRepo = providerRepo;
    }

    /** A legacy key may have explicit grants without a team. Key access is checked by the controller. */
    public Integer teamForKey(int keyId) {
        return providerRepo.teamForKey(keyId).orElse(null);
    }

    private Set<Integer> eligibleIds(Integer teamId, boolean models) {
        return models ? providerRepo.eligibleModels(teamId) : providerRepo.eligibleProviders(teamId);
    }

    private Set<Integer> checkScope(Integer teamId, boolean models, List<Integer> ids) {
        Set<Integer> eligible = eligibleIds(teamId, models);
        if (!eligible.containsAll(ids)) {
            throw new ForbiddenException(
                "The team's privacy level excludes a requested model or provider.");
        }
        return eligible;
    }

    private Set<Integer> checkKeyProviderScope(Integer teamId, List<Integer> providerIds) {
        checkScope(teamId, false, providerIds);
        Set<Integer> eligible = providerRepo.keyEligibleProviders(teamId);
        if (!eligible.containsAll(providerIds)) {
            throw new ForbiddenException("A reserved provider requires an explicit provider grant for the key's team.");
        }
        return eligible;
    }

    public List<Map<String, Object>> getPermissionCatalog(Integer teamId, boolean keyScoped) {
        Map<Integer, Map<String, Object>> providers = new LinkedHashMap<>();
        for (PermissionCatalogProjection row : providerRepo.findPermissionCatalog(teamId, keyScoped)) {
            Map<String, Object> provider = providers.computeIfAbsent(row.getProviderId(), id -> {
                Map<String, Object> p = new LinkedHashMap<>();
                p.put("id", id);
                p.put("name", row.getProviderName());
                p.put("reserved", row.getReserved());
                p.put("cloud", row.getCloud());
                p.put("shared_local", row.getSharedLocal());
                p.put("models", new ArrayList<Map<String, Object>>());
                return p;
            });
            if (row.getModelId() != null) {
                @SuppressWarnings("unchecked")
                List<Map<String, Object>> models = (List<Map<String, Object>>) provider.get("models");
                models.add(Map.of("model_id", row.getModelId(), "model_name", row.getModelName()));
            }
        }
        return List.copyOf(providers.values());
    }

    public List<Integer> getApiKeyModelPermissions(int keyId) {
        Set<Integer> allowed = eligibleIds(teamForKey(keyId), true);
        return apiKeyModelRepo.findById_ApiKeyId(keyId).stream()
            .map(p -> p.getId().getModelId()).filter(allowed::contains).toList();
    }

    /**
     * Replaces a key's custom model grants. The team's model permissions are
     * the default for keys without custom permissions, not a ceiling: a key
     * with custom permissions (for example an application key) may hold models
     * the team default does not include.
     */
    @Transactional
    public void setApiKeyModelPermissions(int keyId, List<Integer> modelIds) {
        apiKeyProviderRepo.lockApiKeyPermissions(apiKeyPermsLockKey(keyId));
        Set<Integer> eligible = checkScope(teamForKey(keyId), true, modelIds);
        audit.withCause("direct", () -> replaceGrants(
            apiKeyModelRepo, apiKeyModelRepo.findById_ApiKeyId(keyId), modelIds, eligible,
            p -> p.getId().getModelId(), id -> new ApiKeyModelPermission(keyId, id)));
    }

    /** Edits one custom grant without replacing another administrator's grants. */
    @Transactional
    public void setSingleKeyGrant(int keyId, int resourceId, boolean model, boolean granted) {
        apiKeyProviderRepo.lockApiKeyPermissions(apiKeyPermsLockKey(keyId));
        if (!apiKeyRepository.isEditableCustomKey(keyId)) {
            throw new NotFoundException("Custom-permission key not found.");
        }
        if (granted) {
            Integer teamId = teamForKey(keyId);
            if (model) {
                checkScope(teamId, true, List.of(resourceId));
            } else {
                checkKeyProviderScope(teamId, List.of(resourceId));
            }
        }
        audit.withCause("direct", () -> {
            if (model) {
                var grant = new ApiKeyModelPermission(keyId, resourceId);
                changeGrant(apiKeyModelRepo, grant, grant.getId(), granted);
            } else {
                var grant = new ApiKeyProviderPermission(keyId, resourceId);
                changeGrant(apiKeyProviderRepo, grant, grant.getId(), granted);
            }
        });
        if (!model && !granted) {
            apiKeyProviderRepo.flush();
            audit.withCause("cascade", () -> apiKeyModelRepo.deleteCascadeForApiKey(keyId));
        }
    }

    @Transactional
    public void setSingleTeamModelGrant(int teamId, int modelId, boolean granted) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        if (granted) {
            checkScope(teamId, true, List.of(modelId));
        }
        var grant = new TeamModelPermission(teamId, modelId);
        audit.withCause("direct", () -> changeGrant(teamModelRepo, grant, grant.getId(), granted));
    }

    /**
     * Every alias with its current target model. {@code in_scope} is false
     * when the target lies outside the team's privacy scope: such an alias
     * cannot be granted, and an existing grant gives no access until the
     * alias moves to a model inside the scope.
     */
    public List<Map<String, Object>> getAliasCatalog(Integer teamId) {
        Set<Integer> eligible = eligibleIds(teamId, true);
        return aliasPermissionRepo.findAliasTargets().stream().map(row -> {
            Map<String, Object> alias = new LinkedHashMap<>();
            alias.put("alias_id", row.getAliasId());
            alias.put("alias", row.getAlias());
            alias.put("model_id", row.getModelId());
            alias.put("model_name", row.getModelName());
            alias.put("in_scope", eligible.contains(row.getModelId()));
            return alias;
        }).toList();
    }

    public List<Integer> getTeamAliasPermissions(int teamId) {
        return aliasPermissionRepo.findTeamAliasIds(teamId);
    }

    public List<Integer> getApiKeyAliasPermissions(int keyId) {
        return aliasPermissionRepo.findKeyAliasIds(keyId);
    }

    /**
     * Grants or revokes one alias for a team. Takes the team permission lock
     * like a model grant. A grant requires the current target of the alias to
     * be inside the team's privacy scope.
     */
    @Transactional
    public void setSingleTeamAliasGrant(int teamId, int aliasId, boolean granted) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        if (granted) {
            checkScope(teamId, true, List.of(aliasTarget(aliasId)));
        }
        audit.withCause("direct", () -> {
            if (granted) {
                aliasPermissionRepo.grantTeam(teamId, aliasId);
            } else {
                aliasPermissionRepo.revokeTeam(teamId, aliasId);
            }
        });
    }

    /** Grants or revokes one alias for a key with custom permissions. */
    @Transactional
    public void setSingleKeyAliasGrant(int keyId, int aliasId, boolean granted) {
        apiKeyProviderRepo.lockApiKeyPermissions(apiKeyPermsLockKey(keyId));
        if (!apiKeyRepository.isEditableCustomKey(keyId)) {
            throw new NotFoundException("Custom-permission key not found.");
        }
        if (granted) {
            checkScope(teamForKey(keyId), true, List.of(aliasTarget(aliasId)));
        }
        audit.withCause("direct", () -> {
            if (granted) {
                aliasPermissionRepo.grantKey(keyId, aliasId);
            } else {
                aliasPermissionRepo.revokeKey(keyId, aliasId);
            }
        });
    }

    private int aliasTarget(int aliasId) {
        return aliasPermissionRepo.findTargetModelId(aliasId)
            .orElseThrow(() -> new NotFoundException("Alias not found."));
    }

    public boolean getTeamAllLocalProviders(int teamId) {
        return teamProviderRepo.findAllLocalProviders(teamId)
            .orElseThrow(() -> new NotFoundException("Team not found."));
    }

    @Transactional
    public void setTeamAllLocalProviders(int teamId, boolean enabled) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        boolean before = getTeamAllLocalProviders(teamId);
        if (before != enabled && teamProviderRepo.setAllLocalProviders(teamId, enabled) > 0) {
            settingsAudit.record("team.all_local_providers_changed", "team", teamId, teamId,
                Map.of("all_local_providers", before), Map.of("all_local_providers", enabled));
        }
        // This toggles automatic provider coverage, not the selected models.
    }

    private static <T, ID> void changeGrant(JpaRepository<T, ID> repository, T grant, ID id, boolean enabled) {
        boolean exists = repository.existsById(id);
        if (enabled && !exists) {
            repository.saveAndFlush(grant);
        } else if (!enabled && exists) {
            repository.deleteById(id);
            repository.flush();
        }
    }

    public record CustomKeyPermissions(List<Integer> providerIds, List<Integer> modelIds,
                                       Boolean allLocalProviders, List<Integer> allSyncedModelProviderIds) {
        public CustomKeyPermissions {
            if (providerIds == null || modelIds == null || allLocalProviders == null || allSyncedModelProviderIds == null) {
                throw new IllegalArgumentException("The complete set of custom permissions is required.");
            }
        }
    }

    private boolean keyAllLocalProviders(int keyId) {
        return apiKeyProviderRepo.findAllLocalProviders(keyId)
            .orElseThrow(() -> new NotFoundException("API key not found."));
    }

    @Transactional(readOnly = true)
    public CustomKeyPermissions getCustomKeyPermissions(int keyId) {
        boolean locals = keyAllLocalProviders(keyId);
        Set<Integer> eligible = providerRepo.keyEligibleProviders(teamForKey(keyId));
        var grants = apiKeyProviderRepo.findById_ApiKeyId(keyId).stream()
            .filter(g -> eligible.contains(g.getId().getProviderId())).toList();
        return new CustomKeyPermissions(grants.stream().map(g -> g.getId().getProviderId()).toList(),
            getApiKeyModelPermissions(keyId), locals, syncedProviderIds(grants));
    }

    private static List<Integer> syncedProviderIds(List<ApiKeyProviderPermission> grants) {
        return grants.stream().filter(ApiKeyProviderPermission::isAllSyncedModels)
            .map(g -> g.getId().getProviderId()).sorted().toList();
    }

    /** Save the provider and model selections together so a cascade cannot race a model write. */
    @Transactional
    public void setCustomKeyPermissions(int keyId, CustomKeyPermissions request) {
        apiKeyProviderRepo.lockApiKeyPermissions(apiKeyPermsLockKey(keyId));
        boolean previousLocal = keyAllLocalProviders(keyId);
        Integer teamId = teamForKey(keyId);
        Set<Integer> eligible = checkKeyProviderScope(teamId, request.providerIds());
        Set<Integer> selected = Set.copyOf(request.providerIds());
        Set<Integer> synced = Set.copyOf(request.allSyncedModelProviderIds());
        if (!selected.containsAll(synced) || providerRepo.findAllById(synced).stream()
                .anyMatch(p -> p.getProviderType() != ProviderType.cloud)) {
            throw new IllegalArgumentException("Choose a granted cloud provider for automatic model access.");
        }

        var current = apiKeyProviderRepo.findById_ApiKeyId(keyId);
        var previousSynced = syncedProviderIds(current);
        if (previousLocal != request.allLocalProviders()) {
            apiKeyProviderRepo.setAllLocalProviders(keyId, request.allLocalProviders());
            settingsAudit.record("api_key.all_local_providers_changed", "api_key", keyId, teamId,
                Map.of("all_local_providers", previousLocal), Map.of("all_local_providers", request.allLocalProviders()));
        }
        boolean revoked = current.stream().map(g -> g.getId().getProviderId())
            .anyMatch(id -> eligible.contains(id) && !selected.contains(id));
        audit.withCause("direct", () -> {
            replaceGrants(apiKeyProviderRepo, current, request.providerIds(), eligible,
                g -> g.getId().getProviderId(), id -> new ApiKeyProviderPermission(keyId, id));
            apiKeyProviderRepo.flush();
        });
        var grants = apiKeyProviderRepo.findById_ApiKeyId(keyId);
        for (var grant : grants) {
            int id = grant.getId().getProviderId();
            if (eligible.contains(id)) grant.setAllSyncedModels(synced.contains(id));
        }
        var updatedSynced = syncedProviderIds(grants);
        if (!previousSynced.equals(updatedSynced)) {
            settingsAudit.record("api_key.cloud_model_auto_access_changed", "api_key", keyId, teamId,
                Map.of("provider_ids", previousSynced), Map.of("provider_ids", updatedSynced));
        }
        setApiKeyModelPermissions(keyId, request.modelIds());
        if (revoked) {
            audit.withCause("cascade", () -> apiKeyModelRepo.deleteCascadeForApiKey(keyId));
        }
    }

    public List<Integer> getApiKeyProviderPermissions(int keyId) {
        Set<Integer> allowed = providerRepo.keyEligibleProviders(teamForKey(keyId));
        return apiKeyProviderRepo.findById_ApiKeyId(keyId).stream()
            .map(p -> p.getId().getProviderId()).filter(allowed::contains).toList();
    }

    /**
     * Replaces a key's custom provider grants independently of the team's
     * provider permissions, then drops the key's model grants that none of its
     * remaining providers serve.
     */
    @Transactional
    public void setApiKeyProviderPermissions(int keyId, List<Integer> providerIds) {
        apiKeyProviderRepo.lockApiKeyPermissions(apiKeyPermsLockKey(keyId));
        Set<Integer> eligible = checkKeyProviderScope(teamForKey(keyId), providerIds);
        audit.withCause("direct", () -> replaceGrants(
            apiKeyProviderRepo, apiKeyProviderRepo.findById_ApiKeyId(keyId), providerIds, eligible,
            p -> p.getId().getProviderId(), id -> new ApiKeyProviderPermission(keyId, id)));
        audit.withCause("cascade", () -> apiKeyModelRepo.deleteCascadeForApiKey(keyId));
    }

    public List<Integer> getTeamModelPermissions(int teamId) {
        Set<Integer> allowed = eligibleIds(teamId, true);
        return teamModelRepo.findById_TeamId(teamId).stream()
            .map(p -> p.getId().getModelId()).filter(allowed::contains).toList();
    }

    @Transactional
    public void setTeamModelPermissions(int teamId, List<Integer> modelIds) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        Set<Integer> eligible = checkScope(teamId, true, modelIds);
        audit.withCause("direct", () -> replaceGrants(
            teamModelRepo, teamModelRepo.findById_TeamId(teamId), modelIds, eligible,
            p -> p.getId().getModelId(), id -> new TeamModelPermission(teamId, id)));
    }

    public List<Integer> getEffectiveTeamProviders(int teamId) {
        return teamProviderRepo.findEffectiveProviderIds(teamId);
    }

    public List<Integer> getTeamProviderPermissions(int teamId) {
        Set<Integer> allowed = eligibleIds(teamId, false);
        return teamProviderRepo.findById_TeamId(teamId).stream()
            .map(p -> p.getId().getProviderId()).filter(allowed::contains).toList();
    }

    @Transactional
    public void setTeamProviderPermissions(int teamId, List<Integer> providerIds) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        Set<Integer> eligible = checkScope(teamId, false, providerIds);
        audit.withCause("direct", () -> replaceGrants(
            teamProviderRepo, teamProviderRepo.findById_TeamId(teamId), providerIds, eligible,
            p -> p.getId().getProviderId(), id -> new TeamProviderPermission(teamId, id)));
        audit.withCause("cascade", () -> teamModelRepo.deleteCascadeForTeam(teamId));
    }

    /**
     * Atomic one-click repair (model access page): appends a single
     * team-provider grant. Unlike the full-set PUT above — which works from a
     * client-side snapshot and can clobber a concurrent admin edit — this is a
     * single upsert that touches nothing but the requested row, so the team's
     * other grants and the model-grant cascade are left alone.
     */
    @Transactional
    public void addTeamProviderPermission(int teamId, Integer providerId) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        checkScope(teamId, false, List.of(providerId));
        audit.withCause("repair", () -> teamProviderRepo.grantIfAbsent(teamId, providerId));
    }

    /**
     * Atomic counterpart of {@link #addTeamProviderPermission}: removes a
     * single team-provider grant (one-click de-provisioning from the model
     * access page). The targeted delete never reads or replaces the team's
     * other provider grants, so a concurrent permission edit cannot be
     * undone by a stale client snapshot. Unlike the add path, it then runs
     * the model-grant cascade in the same transaction: the revoke itself is
     * what can orphan model grants (revoking the last host provider of a
     * model), and the cascade only prunes models no longer reachable through
     * any of the team's remaining grants — exactly what the full-set PUT
     * does.
     */
    @Transactional
    public void removeTeamProviderPermission(int teamId, Integer providerId) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        audit.withCause("direct", () -> teamProviderRepo.revoke(teamId, providerId));
        audit.withCause("cascade", () -> teamModelRepo.deleteCascadeForTeam(teamId));
    }

    public List<EffectiveModelDeployment> getEffectiveModelDeployments(int keyId) {
        return apiKeyRepository.findEffectiveModelDeployments(keyId).stream()
            .map(row -> new EffectiveModelDeployment(row.getModelId(), row.getModelName(),
                row.getProviderId(), row.getProviderName(), row.getProviderType()))
            .toList();
    }

    public record EffectiveModelDeployment(
        int modelId, String modelName, int providerId, String providerName, String providerType) {}

    public List<Integer> getTeamCloudAutoAccess(int teamId) {
        Set<Integer> allowed = eligibleIds(teamId, false);
        return teamProviderRepo.findCloudAutoAccess(teamId).stream().filter(allowed::contains).toList();
    }

    /**
     * The synced cloud deployments that the team defaults include through
     * automatic access, each with the provider that supplies it. Individual
     * model grants and alias grants are not part of this list.
     */
    public List<Map<String, Object>> getTeamAutoAllowedModels(int teamId) {
        return teamProviderRepo.findAutoAllowedModels(teamId).stream().map(row -> {
            Map<String, Object> model = new LinkedHashMap<>();
            model.put("model_id", row.getModelId());
            model.put("model_name", row.getModelName());
            model.put("provider_id", row.getProviderId());
            model.put("provider_name", row.getProviderName());
            return model;
        }).toList();
    }

    @Transactional
    public void setTeamCloudAutoAccess(int teamId, int providerId, boolean enabled) {
        teamProviderRepo.lockTeamProviderPermissions(teamProviderPermsLockKey(teamId));
        if (!teamProviderRepo.existsById(new TeamProviderPermissionId(teamId, providerId))) {
            throw new NotFoundException("The team does not have a grant for this provider.");
        }
        if (enabled) {
            checkScope(teamId, false, List.of(providerId));
            var provider = providerRepo.findById(providerId)
                .orElseThrow(() -> new NotFoundException("Provider not found."));
            if (provider.getProviderType() != ProviderType.cloud) {
                throw new IllegalArgumentException("Automatic model access is available only for cloud providers.");
            }
        }
        int changed = enabled
            ? teamProviderRepo.enableCloudAutoAccess(teamId, providerId)
            : teamProviderRepo.disableCloudAutoAccess(teamId, providerId);
        if (changed > 0) {
            settingsAudit.record("team.cloud_model_auto_access_changed", "provider", providerId, teamId,
                Map.of("auto_cloud_models", !enabled), Map.of("auto_cloud_models", enabled));
        }
    }

    private static <T, ID> void replaceGrants(JpaRepository<T, ID> repository, List<T> current,
                                              List<Integer> requested, Set<Integer> eligible, ToIntFunction<T> targetId,
                                              Function<Integer, T> create) {
        Set<Integer> desired = Set.copyOf(requested);
        Set<Integer> existing = current.stream().map(targetId::applyAsInt)
            .collect(java.util.stream.Collectors.toSet());
        // The editor can replace only grants visible under the current privacy scope.
        repository.deleteAll(current.stream().filter(p -> {
            int id = targetId.applyAsInt(p);
            return eligible.contains(id) && !desired.contains(id);
        }).toList());
        repository.saveAll(desired.stream().filter(id -> !existing.contains(id)).map(create).toList());
    }
}
