package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.stream.Collectors;

import org.springframework.stereotype.Service;

import de.tum.cit.aet.logos.logoswebservice.common.NotFoundException;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelAccessResponseDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelAccessResponseDTO.HostingProviderDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelAccessResponseDTO.KeyAccessDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelAccessResponseDTO.ModelDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelAccessResponseDTO.ProviderGrantDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelAccessResponseDTO.TeamAccessDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelCapabilities;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.AliasPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.AliasPermissionRepository.AliasGrantOwnerProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelAccessMatrixProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelCapabilitiesRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelWithPriceProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamModelPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.ApiKeyRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.CustomPermissionKeyProjection;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.KeyProviderGrantProjection;

/**
 * Builds the read-only access matrix for a single model: its hosting
 * providers, the team-level model/provider grants, and the custom-permission
 * API keys with grants touching the model. Effective access comes from the
 * same deployment pairs as inference, including automatic cloud grants.
 */
@Service
public class ModelAccessService {

    private final ModelRepository modelRepository;
    private final ModelProviderRepository modelProviderRepository;
    private final TeamModelPermissionRepository teamModelPermissionRepository;
    private final ModelCapabilitiesRepository modelCapabilitiesRepository;
    private final ApiKeyRepository apiKeyRepository;
    private final AliasPermissionRepository aliasPermissionRepository;

    public ModelAccessService(ModelRepository modelRepository,
                              ModelProviderRepository modelProviderRepository,
                              TeamModelPermissionRepository teamModelPermissionRepository,
                              ModelCapabilitiesRepository modelCapabilitiesRepository,
                              ApiKeyRepository apiKeyRepository,
                              AliasPermissionRepository aliasPermissionRepository) {
        this.aliasPermissionRepository = aliasPermissionRepository;
        this.modelRepository = modelRepository;
        this.modelProviderRepository = modelProviderRepository;
        this.teamModelPermissionRepository = teamModelPermissionRepository;
        this.modelCapabilitiesRepository = modelCapabilitiesRepository;
        this.apiKeyRepository = apiKeyRepository;
    }

    public ModelAccessResponseDTO getModelAccess(int modelId) {
        ModelWithPriceProjection model = modelRepository.findWithPricingById(modelId)
            .orElseThrow(() -> new NotFoundException("Model not found: " + modelId));

        List<HostingProviderDTO> providers = modelProviderRepository
            .findHostingProvidersWithUsage(modelId).stream()
            .map(p -> new HostingProviderDTO(
                p.getProviderId(), p.getName(), p.getProviderType(), p.getPrivacyLevel(), p.getReserved(),
                p.getRequestCount(), p.getLastRequestAt()))
            .toList();

        ModelDTO modelDTO = new ModelDTO(
            model.getId(),
            model.getName() != null ? model.getName() : "Model " + modelId,
            model.getDescription(),
            model.getTags(),
            splitAliases(model.getAliases()),
            model.getInputUsdPerMillion(),
            model.getOutputUsdPerMillion(),
            modelCapabilitiesRepository.findByModelId(modelId)
                .map(ModelCapabilities::getMaxInputTokens)
                .orElse(null),
            model.getLastUsedAt());

        return new ModelAccessResponseDTO(
            modelDTO,
            providers,
            buildTeamAccess(modelId, providers),
            buildKeyAccess(modelId, providers));
    }

    /**
     * Folds the (team × host provider) matrix rows into one row per team, in
     * team-id order. The provider grant list follows the provider list order
     * so every row carries the same columns.
     */
    private List<TeamAccessDTO> buildTeamAccess(int modelId, List<HostingProviderDTO> providers) {
        Map<Integer, ModelAccessMatrixProjection> teamRows = new LinkedHashMap<>();
        Map<Integer, Map<Integer, ProviderGrantDTO>> providerGrants = new HashMap<>();
        Map<Integer, Set<Integer>> deploymentAccess = new HashMap<>();
        for (ModelAccessMatrixProjection row : teamModelPermissionRepository.findModelAccessMatrix(modelId)) {
            teamRows.putIfAbsent(row.getTeamId(), row);
            if (row.getProviderId() != null) {
                providerGrants.computeIfAbsent(row.getTeamId(), k -> new HashMap<>())
                    .put(row.getProviderId(), new ProviderGrantDTO(row.getProviderId(),
                         Boolean.TRUE.equals(row.getProviderGrant()),
                         Boolean.TRUE.equals(row.getProviderEligible()),
                         Boolean.TRUE.equals(row.getInheritedLocal()), false));
                if (Boolean.TRUE.equals(row.getDeploymentAccess())) {
                    deploymentAccess.computeIfAbsent(row.getTeamId(), k -> new HashSet<>()).add(row.getProviderId());
                }
            }
        }

        Map<Integer, List<String>> aliasGrants = byOwner(aliasPermissionRepository.findTeamAliasGrantsForModel(modelId));
        List<TeamAccessDTO> teams = new ArrayList<>(teamRows.size());
        for (Map.Entry<Integer, ModelAccessMatrixProjection> entry : teamRows.entrySet()) {
            int teamId = entry.getKey();
            boolean modelGrant = Boolean.TRUE.equals(entry.getValue().getModelGrant());
            List<String> teamAliasGrants = aliasGrants.getOrDefault(teamId, List.of());
            List<ProviderGrantDTO> grantsDTO = providerGrantsFor(providers, providerGrants.getOrDefault(teamId, Map.of()));
            Set<Integer> reachable = deploymentAccess.getOrDefault(teamId, Set.of());
            List<Integer> automaticProviderIds = modelGrant || !teamAliasGrants.isEmpty() ? List.of()
                : providers.stream().map(HostingProviderDTO::providerId).filter(reachable::contains).toList();
            teams.add(new TeamAccessDTO(
                teamId,
                entry.getValue().getTeamName(),
                entry.getValue().getPrivacyScope(),
                Boolean.TRUE.equals(entry.getValue().getAllLocalProviders()),
                modelGrant,
                teamAliasGrants,
                grantsDTO,
                automaticProviderIds,
                !reachable.isEmpty()));
        }
        return teams;
    }

    private List<KeyAccessDTO> buildKeyAccess(int modelId, List<HostingProviderDTO> providers) {
        List<CustomPermissionKeyProjection> keys = apiKeyRepository.findCustomPermissionKeysForModel(modelId);
        if (keys.isEmpty()) {
            return List.of();
        }

        List<Integer> keyIds = keys.stream().map(CustomPermissionKeyProjection::getKeyId).toList();
        // Grouped by key; the query already restricts to hosting providers.
        var rows = apiKeyRepository.findProviderGrantsForKeys(keyIds, modelId);
        var automatic = rows.stream().filter(row -> Boolean.TRUE.equals(row.getAutomatic()))
            .collect(Collectors.groupingBy(KeyProviderGrantProjection::getApiKeyId,
                Collectors.mapping(KeyProviderGrantProjection::getProviderId, Collectors.toList())));
        Map<Integer, Map<Integer, ProviderGrantDTO>> grantedProviders = rows
            .stream()
            .collect(Collectors.groupingBy(KeyProviderGrantProjection::getApiKeyId,
                Collectors.toMap(KeyProviderGrantProjection::getProviderId, grant -> new ProviderGrantDTO(
                    grant.getProviderId(), Boolean.TRUE.equals(grant.getGranted()),
                    Boolean.TRUE.equals(grant.getEligible()), Boolean.TRUE.equals(grant.getInheritedLocal()),
                    Boolean.TRUE.equals(grant.getReservedBlocked())))));

        Set<Integer> effectiveKeyIds = Set.copyOf(apiKeyRepository.findEffectiveKeyIdsForModel(keyIds, modelId));
        Map<Integer, List<String>> aliasGrants = byOwner(aliasPermissionRepository.findKeyAliasGrantsForModel(modelId));
        return keys.stream().map(key -> {
            List<ProviderGrantDTO> grantsDTO = providerGrantsFor(providers,
                grantedProviders.getOrDefault(key.getKeyId(), Map.of()));
            boolean modelGrant = Boolean.TRUE.equals(key.getModelGrant());
            return new KeyAccessDTO(
                key.getKeyId(),
                key.getKeyName(),
                key.getIsActive(),
                key.getTeamId(),
                key.getTeamName(),
                key.getPrivacyScope(),
                modelGrant,
                aliasGrants.getOrDefault(key.getKeyId(), List.of()),
                grantsDTO,
                automatic.getOrDefault(key.getKeyId(), List.of()),
                effectiveKeyIds.contains(key.getKeyId()));
        }).toList();
    }

    /** Granted alias names per team or key, in alias order. */
    private static Map<Integer, List<String>> byOwner(List<AliasGrantOwnerProjection> rows) {
        Map<Integer, List<String>> result = new HashMap<>();
        for (AliasGrantOwnerProjection row : rows) {
            result.computeIfAbsent(row.getOwnerId(), k -> new ArrayList<>()).add(row.getAlias());
        }
        return result;
    }

    /** One entry per hosting provider, in provider list order. */
    private List<ProviderGrantDTO> providerGrantsFor(
            List<HostingProviderDTO> providers, Map<Integer, ProviderGrantDTO> grants) {
        return providers.stream()
            .map(p -> grants.getOrDefault(p.providerId(), new ProviderGrantDTO(p.providerId(), false, false, false, false)))
            .toList();
    }

    /** get_models joins aliases with ", "; aliases may not contain commas. */
    private static List<String> splitAliases(String joined) {
        if (joined == null || joined.isBlank()) {
            return List.of();
        }
        return Arrays.stream(joined.split(", ")).toList();
    }
}
