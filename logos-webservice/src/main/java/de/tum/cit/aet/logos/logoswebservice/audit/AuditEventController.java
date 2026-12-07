package de.tum.cit.aet.logos.logoswebservice.audit;

import java.time.Instant;

import org.springframework.http.HttpStatus;
import org.springframework.http.ResponseEntity;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.web.server.ResponseStatusException;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;

/**
 * The Audit Log: the permission changes and the deployments in one history. The deployments are the ones of this
 * environment and a copy of the ones of other environments, if any are set. It is read-only, and only for Logos
 * admins. A deleted key or team stays visible through the names that were recorded with the change.
 */
@RestController
@RequestMapping("/admin/audit-events")
public class AuditEventController {

    private static final int MAX_SOURCE_LENGTH = 255;

    private final AuditEventService service;

    public AuditEventController(AuditEventService service) {
        this.service = service;
    }

    @GetMapping
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<AuditEvents.Page> list(
            @RequestParam(name = "type", required = false) String type,
            @RequestParam(name = "team_id", required = false) Integer teamId,
            @RequestParam(name = "api_key_id", required = false) Integer keyId,
            @RequestParam(name = "model_id", required = false) Integer modelId,
            @RequestParam(name = "provider_id", required = false) Integer providerId,
            @RequestParam(name = "source", required = false) String source,
            @RequestParam(name = "from", required = false) Instant from,
            @RequestParam(name = "to", required = false) Instant to,
            @RequestParam(name = "cursor", required = false) String cursor,
            @RequestParam(name = "limit", defaultValue = "50") int limit) {
        if (limit < 1 || limit > 200 || (type != null && !AuditEvents.isType(type))
                || (source != null && (source.isBlank() || source.length() > MAX_SOURCE_LENGTH))
                || (from != null && to != null && !from.isBefore(to))) {
            throw invalid();
        }
        AuditCursor position = null;
        if (cursor != null) {
            try {
                position = AuditCursor.parse(cursor);
            } catch (IllegalArgumentException e) {
                throw invalid();
            }
        }
        return ResponseEntity.ok(service.list(new AuditEventService.Query(
            type, teamId, keyId, modelId, providerId, source, from, to, position, limit)));
    }

    /** The name of this environment, the other environments of the log and how the last read of each went. */
    @GetMapping("/sources")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<AuditEvents.Sources> sources() {
        return ResponseEntity.ok(service.sources());
    }

    private static ResponseStatusException invalid() {
        return new ResponseStatusException(HttpStatus.BAD_REQUEST,
            "Invalid type, source, time range, cursor or limit (1–200)");
    }
}
