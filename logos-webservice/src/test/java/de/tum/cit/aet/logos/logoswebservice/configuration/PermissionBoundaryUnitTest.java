package de.tum.cit.aet.logos.logoswebservice.configuration;

import java.util.List;
import java.util.Map;
import java.util.Optional;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.mockito.Mock;
import org.mockito.junit.jupiter.MockitoExtension;

import de.tum.cit.aet.logos.logoswebservice.audit.PermissionAuditContext;
import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.configuration.controller.PermissionController;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.SetModelPermissionsRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.SetProviderPermissionsRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.AliasPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ApiKeyModelPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ApiKeyProviderPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.PermissionCatalogProjection;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ProviderRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamModelPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamProviderPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.PermissionService;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.identity.service.ApiKeyAdminService;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.mockito.ArgumentMatchers.anyList;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

/**
 * Team permissions are the default for API keys without custom permissions,
 * not a ceiling for keys with custom permissions.
 */
@ExtendWith(MockitoExtension.class)
class PermissionBoundaryUnitTest {

    private static final int KEY_ID = 3001;
    private static final int TEAM_ID = 2001;
    private static final int USER_ID = 1002;

    @Mock ApiKeyModelPermissionRepository apiKeyModelRepo;
    @Mock ApiKeyProviderPermissionRepository apiKeyProviderRepo;
    @Mock TeamModelPermissionRepository teamModelRepo;
    @Mock TeamProviderPermissionRepository teamProviderRepo;
    @Mock ProviderRepository providerRepo;
    @Mock PermissionAuditContext audit;
    @Mock de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService settingsAudit;
    @Mock ApiKeyAdminService apiKeyAdminService;
    @Mock de.tum.cit.aet.logos.logoswebservice.identity.repository.ApiKeyRepository apiKeyRepository;
    @Mock AliasPermissionRepository aliasPermissionRepo;

    private PermissionService permissionService;
    private PermissionController controller;
    private AuthContext appAdmin;

    @BeforeEach
    void setUp() {
        permissionService = new PermissionService(
            apiKeyModelRepo, apiKeyProviderRepo, teamModelRepo, teamProviderRepo, providerRepo, audit, settingsAudit, apiKeyRepository,
            aliasPermissionRepo);
        org.mockito.Mockito.lenient().doAnswer(invocation -> {
            invocation.getArgument(1, Runnable.class).run();
            return null;
        }).when(audit).withCause(org.mockito.ArgumentMatchers.anyString(), org.mockito.ArgumentMatchers.any(Runnable.class));
        controller = new PermissionController(permissionService, apiKeyAdminService);
        appAdmin = new AuthContext(USER_ID, Role.Names.APP_ADMIN);
    }

    private void keyBelongsToOwnedTeam() {
        when(providerRepo.teamForKey(KEY_ID)).thenReturn(Optional.of(TEAM_ID));
        org.mockito.Mockito.lenient().when(providerRepo.eligibleModels(TEAM_ID)).thenReturn(java.util.Set.of(5001));
        org.mockito.Mockito.lenient().when(providerRepo.eligibleProviders(TEAM_ID)).thenReturn(java.util.Set.of(6001));
        when(apiKeyAdminService.getKeyById(KEY_ID))
            .thenReturn(Optional.of(Map.of("team_id", TEAM_ID)));
        when(apiKeyAdminService.isTeamOwner(TEAM_ID, USER_ID)).thenReturn(true);
    }

    @Test
    void teamOwnerCanGrantAProviderThatTheTeamDoesNotHave() {
        keyBelongsToOwnedTeam();
        when(providerRepo.keyEligibleProviders(TEAM_ID)).thenReturn(java.util.Set.of(6001));

        assertEquals(200, controller.setApiKeyProviderPermissions(
            KEY_ID, new SetProviderPermissionsRequestDTO(List.of(6001)), appAdmin).getStatusCode().value());

        verify(apiKeyProviderRepo).lockApiKeyPermissions(PermissionService.apiKeyPermsLockKey(KEY_ID));
        verify(apiKeyProviderRepo).deleteAll(anyList());
        verify(apiKeyProviderRepo).saveAll(anyList());
        verify(apiKeyModelRepo).deleteCascadeForApiKey(KEY_ID);
        verifyNoInteractions(teamProviderRepo, teamModelRepo);
    }

    @Test
    void teamOwnerCanGrantAModelThatTheTeamDoesNotHave() {
        keyBelongsToOwnedTeam();

        assertEquals(200, controller.setApiKeyModelPermissions(
            KEY_ID, new SetModelPermissionsRequestDTO(List.of(5001)), appAdmin).getStatusCode().value());

        verify(apiKeyProviderRepo).lockApiKeyPermissions(PermissionService.apiKeyPermsLockKey(KEY_ID));
        verify(apiKeyModelRepo).deleteAll(anyList());
        verify(apiKeyModelRepo).saveAll(anyList());
        verifyNoInteractions(teamProviderRepo, teamModelRepo);
    }

    @Test
    void teamOwnerCanGrantAnAliasToAKeyOfTheTeam() {
        keyBelongsToOwnedTeam();
        when(apiKeyRepository.isEditableCustomKey(KEY_ID)).thenReturn(true);
        when(aliasPermissionRepo.findTargetModelId(8001)).thenReturn(Optional.of(5001));

        assertEquals(204, controller.setSingleKeyAliasGrant(
            KEY_ID, 8001, new PermissionController.GrantRequest(true), appAdmin).getStatusCode().value());

        verify(apiKeyProviderRepo).lockApiKeyPermissions(PermissionService.apiKeyPermsLockKey(KEY_ID));
        verify(aliasPermissionRepo).grantKey(KEY_ID, 8001);
        verifyNoInteractions(teamProviderRepo, teamModelRepo);
    }

    @Test
    void anAliasWhoseTargetIsOutsideThePrivacyScopeCannotBeGranted() {
        keyBelongsToOwnedTeam();
        when(apiKeyRepository.isEditableCustomKey(KEY_ID)).thenReturn(true);
        when(aliasPermissionRepo.findTargetModelId(8001)).thenReturn(Optional.of(5002));

        org.junit.jupiter.api.Assertions.assertThrows(
            de.tum.cit.aet.logos.logoswebservice.common.ForbiddenException.class,
            () -> controller.setSingleKeyAliasGrant(KEY_ID, 8001, new PermissionController.GrantRequest(true), appAdmin));
        org.mockito.Mockito.verify(aliasPermissionRepo, org.mockito.Mockito.never())
            .grantKey(org.mockito.ArgumentMatchers.anyInt(), org.mockito.ArgumentMatchers.anyInt());
    }

    @Test
    void aliasCatalogMarksTargetsOutsideThePrivacyScope() {
        when(providerRepo.eligibleModels(TEAM_ID)).thenReturn(java.util.Set.of(5001));
        when(aliasPermissionRepo.findAliasTargets()).thenReturn(List.of(
            alias(8001, "team-default", 5001, "model-a"), alias(8002, "team-large", 5002, "model-b")));

        List<Map<String, Object>> catalog = permissionService.getAliasCatalog(TEAM_ID);

        assertEquals(List.of(
            Map.of("alias_id", 8001, "alias", "team-default", "model_id", 5001, "model_name", "model-a", "in_scope", true),
            Map.of("alias_id", 8002, "alias", "team-large", "model_id", 5002, "model_name", "model-b", "in_scope", false)),
            catalog);
    }

    @Test
    void changingTeamModelPermissionsLeavesApiKeyGrantsAlone() {
        permissionService.setTeamModelPermissions(TEAM_ID, List.of());

        verifyNoInteractions(apiKeyModelRepo, apiKeyProviderRepo);
    }

    @Test
    void changingTeamProviderPermissionsLeavesApiKeyGrantsAlone() {
        permissionService.setTeamProviderPermissions(TEAM_ID, List.of());
        permissionService.removeTeamProviderPermission(TEAM_ID, 6001);

        verifyNoInteractions(apiKeyModelRepo, apiKeyProviderRepo);
    }

    @Test
    void permissionCatalogGroupsModelsByProviderAndKeepsProvidersWithoutModels() {
        when(providerRepo.findPermissionCatalog(TEAM_ID, false)).thenReturn(List.of(
            row(6001, "cloud", 5001, "gpt-4"),
            row(6001, "cloud", 5002, "gpt-3.5"),
            row(6002, "empty", null, null)));

        List<Map<String, Object>> catalog = permissionService.getPermissionCatalog(TEAM_ID, false);

        assertEquals(List.of(
            Map.of("id", 6001, "name", "cloud", "reserved", false, "cloud", true, "shared_local", false, "models", List.of(
                Map.of("model_id", 5001, "model_name", "gpt-4"),
                Map.of("model_id", 5002, "model_name", "gpt-3.5"))),
            Map.of("id", 6002, "name", "empty", "reserved", false, "cloud", true, "shared_local", false, "models", List.of())), catalog);
    }

    private static AliasPermissionRepository.AliasTargetProjection alias(
            Integer aliasId, String alias, Integer modelId, String modelName) {
        return new AliasPermissionRepository.AliasTargetProjection() {
            @Override public Integer getAliasId() { return aliasId; }
            @Override public String getAlias() { return alias; }
            @Override public Integer getModelId() { return modelId; }
            @Override public String getModelName() { return modelName; }
        };
    }

    private static PermissionCatalogProjection row(
            Integer providerId, String providerName, Integer modelId, String modelName) {
        return new PermissionCatalogProjection() {
            @Override public Integer getProviderId() { return providerId; }
            @Override public String getProviderName() { return providerName; }
            @Override public boolean getReserved() { return false; }
            @Override public boolean getCloud() { return true; }
            @Override public boolean getSharedLocal() { return false; }
            @Override public Integer getModelId() { return modelId; }
            @Override public String getModelName() { return modelName; }
        };
    }
}
