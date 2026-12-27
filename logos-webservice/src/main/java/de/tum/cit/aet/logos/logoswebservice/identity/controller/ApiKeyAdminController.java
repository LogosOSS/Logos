package de.tum.cit.aet.logos.logoswebservice.identity.controller;

import de.tum.cit.aet.logos.logoswebservice.identity.dto.CreateAppKeyRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.identity.dto.UpdateApiKeyRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.identity.service.ApiKeyAdminService;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.ApiKeyEnvironment;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import org.springframework.http.ResponseEntity;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.*;

import java.util.Map;
import java.util.Optional;

@RestController
@RequestMapping("/admin")
public class ApiKeyAdminController {

    private final ApiKeyAdminService service;

    public ApiKeyAdminController(ApiKeyAdminService service) {
        this.service = service;
    }

    @PostMapping("/teams/{teamId}/api-keys")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> createAppKey(
            @PathVariable Integer teamId,
            @RequestBody CreateAppKeyRequestDTO body,
            @RequestAttribute("authContext") AuthContext auth) {
        if (Role.APP_ADMIN.matches(auth.role()) && !service.isTeamOwner(teamId, auth.userId())) {
            return ResponseEntity.status(403).body(Map.of("detail", "Team owner access required"));
        }
        Optional<ApiKeyEnvironment> type = ApiKeyEnvironment.parse(body.environmentType());
        if (type.isEmpty()) {
            return ResponseEntity.status(400).body(Map.of("detail", ApiKeyAdminService.ENVIRONMENT_TYPE_ERROR));
        }
        boolean nameGiven = body.environment() != null && !body.environment().isBlank();
        // An empty name is generated from the type; a given one is used as typed.
        String env = nameGiven
            ? ApiKeyAdminService.normalizeEnvironmentName(body.environment())
            : service.generateEnvironmentName(teamId, type.get());
        if (env == null) {
            return ResponseEntity.status(400).body(Map.of("detail", ApiKeyAdminService.ENVIRONMENT_NAME_ERROR));
        }
        if (nameGiven && service.duplicateAppKeyExists(teamId, env)) {
            return ResponseEntity.status(400).body(Map.of("detail",
                "An active application key for environment '" + env + "' already exists in this team."));
        }
        body = new CreateAppKeyRequestDTO(body.name(), body.keyType(), env, body.environmentType(), body.log(),
            body.settings(), body.useCustomPermissions());
        return ResponseEntity.ok(service.createAppKey(teamId, body));
    }

    @DeleteMapping("/api-keys/{keyId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> deactivateKey(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        Optional<Map<String, Object>> keyInfo = service.getKeyById(keyId);
        if (keyInfo.isEmpty()) return ResponseEntity.status(404).body(Map.of("detail", "API Key not found"));
        if (Role.APP_ADMIN.matches(auth.role())) {
            Integer teamId = (Integer) keyInfo.get().get("team_id");
            if (teamId == null || !service.isTeamOwner(teamId, auth.userId())) {
                return ResponseEntity.status(403).body(Map.of("detail", "Team owner access required to delete this key"));
            }
        }
        if ("developer".equals(keyInfo.get().get("key_type"))) {
            // A developer key exists exactly as long as its holder's membership:
            // membership sync would bring a deactivated one straight back.
            return ResponseEntity.status(409).body(Map.of("detail",
                "Developer keys cannot be deleted on their own. Rotate the key to invalidate its value, "
                    + "or remove the member from the team to revoke their access."));
        }
        service.deactivateKey(keyId);
        return ResponseEntity.ok(Map.of("result", "API Key deleted successfully"));
    }

    @PostMapping("/api-keys/{keyId}/rotate")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> rotateKey(
            @PathVariable Integer keyId,
            @RequestAttribute("authContext") AuthContext auth) {
        Optional<Map<String, Object>> keyInfo = service.getKeyById(keyId);
        if (keyInfo.isEmpty()) return ResponseEntity.status(404).body(Map.of("detail", "API Key not found"));
        if (Role.APP_ADMIN.matches(auth.role())) {
            Integer teamId = (Integer) keyInfo.get().get("team_id");
            if (teamId == null || !service.isTeamOwner(teamId, auth.userId())) {
                return ResponseEntity.status(403).body(Map.of("detail", "Team owner access required"));
            }
        }
        return service.rotateKey(keyId, auth.userId())
            .<ResponseEntity<?>>map(ResponseEntity::ok)
            .orElseGet(() -> ResponseEntity.status(404).body(Map.of("detail", "API Key not found")));
    }

    @PatchMapping("/api-keys/{keyId}")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> updateKey(
            @PathVariable Integer keyId,
            @RequestBody UpdateApiKeyRequestDTO body,
            @RequestAttribute("authContext") AuthContext auth) {
        Optional<Map<String, Object>> keyInfo = service.getKeyById(keyId);
        if (keyInfo.isEmpty()) return ResponseEntity.status(404).body(Map.of("detail", "API Key not found"));
        if (Role.APP_ADMIN.matches(auth.role())) {
            Integer teamId = (Integer) keyInfo.get().get("team_id");
            if (teamId == null || !service.isTeamOwner(teamId, auth.userId())) {
                return ResponseEntity.status(403).body(Map.of("detail", "Team owner access required"));
            }
        }
        if ("application".equals(String.valueOf(keyInfo.get().get("key_type")))) {
            if (body.environment() != null && ApiKeyAdminService.normalizeEnvironmentName(body.environment()) == null) {
                return ResponseEntity.status(400).body(Map.of("detail", ApiKeyAdminService.ENVIRONMENT_NAME_ERROR));
            }
            if (body.environmentType() != null && ApiKeyEnvironment.parse(body.environmentType()).isEmpty()) {
                return ResponseEntity.status(400).body(Map.of("detail", ApiKeyAdminService.ENVIRONMENT_TYPE_ERROR));
            }
        }
        return ResponseEntity.ok(service.updateKey(keyId, body));
    }

    @GetMapping("/teams/{teamId}/api-keys")
    @PreAuthorize("hasAnyAuthority('" + Role.Names.LOGOS_ADMIN + "', '" + Role.Names.APP_ADMIN + "')")
    public ResponseEntity<?> getTeamApiKeys(
            @PathVariable Integer teamId,
            @RequestAttribute("authContext") AuthContext auth) {
        if (Role.APP_ADMIN.matches(auth.role()) && !service.isTeamOwner(teamId, auth.userId())) {
            return ResponseEntity.status(403).body(Map.of("detail", "Team owner access required"));
        }
        return ResponseEntity.ok(service.getKeysForTeam(teamId, auth.userId()));
    }
}
