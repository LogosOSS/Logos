package de.tum.cit.aet.logos.logoswebservice.configuration.controller;

import java.util.Map;
import java.util.Optional;

import org.springframework.http.ResponseEntity;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.DeleteMapping;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.PutMapping;
import org.springframework.web.bind.annotation.RequestAttribute;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.common.ForbiddenException;
import de.tum.cit.aet.logos.logoswebservice.common.NotFoundException;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.SetModelPermissionsRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.SetProviderPermissionsRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.PermissionService;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.PermissionService.CustomKeyPermissions;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.identity.service.ApiKeyAdminService;

import static de.tum.cit.aet.logos.logoswebservice.identity.controller.UserController.isLogosAdmin;

@RestController
@RequestMapping("/admin")
public class PermissionController {

    private final PermissionService permissionService;
    private final ApiKeyAdminService apiKeyService;

    public PermissionController(PermissionService permissionService, ApiKeyAdminService apiKeyService) {
        this.permissionService = permissionService;
        this.apiKeyService = apiKeyService;
    }

    /**
     * Providers and their models that the custom permissions of the key can
     * include: the whole catalog, without provider URLs or credentials. Open
     * to Logos admins and to the owner of the key's team.
     */
    @GetMapping("/api-keys/{keyId}/permission-catalog")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getApiKeyPermissionCatalog(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return ResponseEntity.ok(permissionService.getPermissionCatalog(permissionService.teamForKey(keyId), true));
    }

    @GetMapping("/api-keys/{keyId}/effective-model-deployments")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getEffectiveModelDeployments(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return ResponseEntity.ok(permissionService.getEffectiveModelDeployments(keyId));
    }

    @GetMapping("/api-keys/{keyId}/model-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getApiKeyModelPermissions(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return ResponseEntity.ok(permissionService.getApiKeyModelPermissions(keyId));
    }

    @PutMapping("/api-keys/{keyId}/model-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> setApiKeyModelPermissions(
            @PathVariable Integer keyId,
            @RequestBody SetModelPermissionsRequestDTO body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        permissionService.setApiKeyModelPermissions(keyId, body.modelIds());
        return ResponseEntity.ok(Map.of("result", "API Key model permissions updated"));
    }

    @GetMapping("/api-keys/{keyId}/custom-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public CustomKeyPermissions getCustomKeyPermissions(
            @PathVariable Integer keyId, @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return permissionService.getCustomKeyPermissions(keyId);
    }

    @PutMapping("/api-keys/{keyId}/custom-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<Void> setCustomKeyPermissions(
            @PathVariable Integer keyId, @RequestBody CustomKeyPermissions body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        permissionService.setCustomKeyPermissions(keyId, body);
        return ResponseEntity.noContent().build();
    }

    @GetMapping("/api-keys/{keyId}/provider-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getApiKeyProviderPermissions(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return ResponseEntity.ok(permissionService.getApiKeyProviderPermissions(keyId));
    }

    @PutMapping("/api-keys/{keyId}/provider-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> setApiKeyProviderPermissions(
            @PathVariable Integer keyId,
            @RequestBody SetProviderPermissionsRequestDTO body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        permissionService.setApiKeyProviderPermissions(keyId, body.providerIds());
        return ResponseEntity.ok(Map.of("result", "API Key provider permissions updated"));
    }

    @GetMapping("/teams/{teamId}/permission-catalog")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamCatalog(@PathVariable Integer teamId, @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return ResponseEntity.ok(permissionService.getPermissionCatalog(teamId, false));
    }

    @GetMapping("/teams/{teamId}/model-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamModelPermissions(
            @PathVariable Integer teamId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return ResponseEntity.ok(permissionService.getTeamModelPermissions(teamId));
    }

    @PutMapping("/teams/{teamId}/model-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> setTeamModelPermissions(
            @PathVariable Integer teamId,
            @RequestBody SetModelPermissionsRequestDTO body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        permissionService.setTeamModelPermissions(teamId, body.modelIds());
        return ResponseEntity.ok(Map.of("result", "Team model permissions updated"));
    }

    @GetMapping("/teams/{teamId}/provider-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamProviderPermissions(
            @PathVariable Integer teamId,
            @RequestParam(defaultValue = "false") boolean effective,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return ResponseEntity.ok(effective ? permissionService.getEffectiveTeamProviders(teamId)
            : permissionService.getTeamProviderPermissions(teamId));
    }

    @PutMapping("/teams/{teamId}/provider-permissions")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> setTeamProviderPermissions(
            @PathVariable Integer teamId,
            @RequestBody SetProviderPermissionsRequestDTO body) {
        permissionService.setTeamProviderPermissions(teamId, body.providerIds());
        return ResponseEntity.ok(Map.of("result", "Team provider permissions updated"));
    }

    // Keep the Azure paths available to clients that predate the cloud-wide setting.
    @GetMapping({"/teams/{teamId}/cloud-model-auto-access", "/teams/{teamId}/azure-model-auto-access"})
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> getTeamCloudAutoAccess(@PathVariable Integer teamId) {
        return ResponseEntity.ok(permissionService.getTeamCloudAutoAccess(teamId));
    }

    @PutMapping({"/teams/{teamId}/cloud-model-auto-access/{providerId}",
        "/teams/{teamId}/azure-model-auto-access/{providerId}"})
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> setTeamCloudAutoAccess(
            @PathVariable Integer teamId, @PathVariable Integer providerId,
            @RequestBody CloudAutoAccessRequest body) {
        if (body.enabled() == null) {
            return ResponseEntity.badRequest().body(Map.of("error", "enabled is required"));
        }
        permissionService.setTeamCloudAutoAccess(teamId, providerId, body.enabled());
        return ResponseEntity.noContent().build();
    }

    public record CloudAutoAccessRequest(Boolean enabled) {}

    @GetMapping("/teams/{teamId}/auto-allowed-models")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamAutoAllowedModels(
            @PathVariable Integer teamId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return ResponseEntity.ok(permissionService.getTeamAutoAllowedModels(teamId));
    }

    /**
     * One-click repair from the model access page: atomically adds a single
     * team-provider grant without replacing the team's other grants.
     */
    @PostMapping("/teams/{teamId}/provider-permissions/{providerId}")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> addTeamProviderPermission(
            @PathVariable Integer teamId,
            @PathVariable Integer providerId) {
        permissionService.addTeamProviderPermission(teamId, providerId);
        return ResponseEntity.ok(Map.of("result", "Team provider permission added"));
    }

    /**
     * One-click de-provisioning from the model access page: atomically removes
     * a single team-provider grant without replacing the team's other grants,
     * and prunes model grants orphaned by the revoke in the same transaction.
     */
    @DeleteMapping("/teams/{teamId}/provider-permissions/{providerId}")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> removeTeamProviderPermission(
            @PathVariable Integer teamId,
            @PathVariable Integer providerId) {
        permissionService.removeTeamProviderPermission(teamId, providerId);
        return ResponseEntity.ok(Map.of("result", "Team provider permission removed"));
    }

    @PutMapping("/api-keys/{keyId}/model-permissions/{modelId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<Void> setSingleKeyModelGrant(
            @PathVariable int keyId, @PathVariable int modelId, @RequestBody GrantRequest body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        permissionService.setSingleKeyGrant(keyId, modelId, true, body.enabled());
        return ResponseEntity.noContent().build();
    }

    @PutMapping("/api-keys/{keyId}/provider-permissions/{providerId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<Void> setSingleKeyProviderGrant(
            @PathVariable int keyId, @PathVariable int providerId, @RequestBody GrantRequest body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        permissionService.setSingleKeyGrant(keyId, providerId, false, body.enabled());
        return ResponseEntity.noContent().build();
    }

    @PutMapping("/teams/{teamId}/model-permissions/{modelId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<Void> setSingleTeamModelGrant(
            @PathVariable int teamId, @PathVariable int modelId, @RequestBody GrantRequest body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        permissionService.setSingleTeamModelGrant(teamId, modelId, body.enabled());
        return ResponseEntity.noContent().build();
    }

    /**
     * Every model alias with its current target model, and whether the
     * target is inside the privacy scope of the key's team.
     */
    @GetMapping("/api-keys/{keyId}/permission-catalog/aliases")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getApiKeyAliasCatalog(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return ResponseEntity.ok(permissionService.getAliasCatalog(permissionService.teamForKey(keyId)));
    }

    @GetMapping("/teams/{teamId}/permission-catalog/aliases")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamAliasCatalog(
            @PathVariable Integer teamId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return ResponseEntity.ok(permissionService.getAliasCatalog(teamId));
    }

    @GetMapping("/api-keys/{keyId}/alias-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getApiKeyAliasPermissions(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        return ResponseEntity.ok(permissionService.getApiKeyAliasPermissions(keyId));
    }

    /** Grants one alias to a key with custom permissions: access follows the alias when it moves. */
    @PutMapping("/api-keys/{keyId}/alias-permissions/{aliasId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<Void> setSingleKeyAliasGrant(
            @PathVariable int keyId, @PathVariable int aliasId, @RequestBody GrantRequest body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceKeyAccess(keyId, auth);
        permissionService.setSingleKeyAliasGrant(keyId, aliasId, body.enabled());
        return ResponseEntity.noContent().build();
    }

    @GetMapping("/teams/{teamId}/alias-permissions")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamAliasPermissions(
            @PathVariable Integer teamId,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return ResponseEntity.ok(permissionService.getTeamAliasPermissions(teamId));
    }

    /** Grants one alias to a team: access follows the alias when it moves. */
    @PutMapping("/teams/{teamId}/alias-permissions/{aliasId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<Void> setSingleTeamAliasGrant(
            @PathVariable int teamId, @PathVariable int aliasId, @RequestBody GrantRequest body,
            @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        permissionService.setSingleTeamAliasGrant(teamId, aliasId, body.enabled());
        return ResponseEntity.noContent().build();
    }

    @GetMapping("/teams/{teamId}/all-local-providers")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public GrantRequest getAllLocalProviders(@PathVariable int teamId, @RequestAttribute("authContext") AuthContext auth) {
        enforceTeamAccess(teamId, auth);
        return new GrantRequest(permissionService.getTeamAllLocalProviders(teamId));
    }

    @PutMapping("/teams/{teamId}/all-local-providers")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<Void> setAllLocalProviders(@PathVariable int teamId, @RequestBody GrantRequest body) {
        permissionService.setTeamAllLocalProviders(teamId, body.enabled());
        return ResponseEntity.noContent().build();
    }

    public record GrantRequest(Boolean enabled) {
        public GrantRequest {
            if (enabled == null) {
                throw new IllegalArgumentException("enabled is required");
            }
        }
    }

    private void enforceKeyAccess(Integer keyId, AuthContext auth) {
        Optional<Map<String, Object>> keyInfo = apiKeyService.getKeyById(keyId);
        if (keyInfo.isEmpty()) throw new NotFoundException("API Key not found");
        if (Role.APP_ADMIN.matches(auth.role())) {
            Integer teamId = (Integer) keyInfo.get().get("team_id");
            if (teamId == null || auth.userId() == null || !apiKeyService.isTeamOwner(teamId, auth.userId())) {
                throw new ForbiddenException("Team owner access required");
            }
        }
    }

    private void enforceTeamAccess(Integer teamId, AuthContext auth) {
        if (!isLogosAdmin(auth)
                && (auth.userId() == null || !apiKeyService.isTeamOwner(teamId, auth.userId()))) {
            throw new ForbiddenException("Logos Admin or team owner access required");
        }
    }
}
