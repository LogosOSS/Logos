package de.tum.cit.aet.logos.logoswebservice.configuration.controller;

import java.util.HashMap;
import java.util.Map;

import org.springframework.http.ResponseEntity;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestAttribute;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RestController;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.RemoteCodeRejectionRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.RemoteCodeRejectionService;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;

/** The decision of the Logos admins about a newer commit of a model that runs custom code. */
@RestController
@RequestMapping("/logosdb/remote_code")
public class RemoteCodeController {

    private final RemoteCodeRejectionService rejections;

    public RemoteCodeController(RemoteCodeRejectionService rejections) {
        this.rejections = rejections;
    }

    /** The commit declined for a model, or null. */
    @PostMapping("/rejection")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> rejection(@RequestBody RemoteCodeRejectionRequestDTO req) {
        if (req.modelName() == null || req.modelName().isBlank()) {
            return ResponseEntity.badRequest().body(Map.of("error", "model_name is required"));
        }
        Map<String, Object> body = new HashMap<>();
        body.put("commit", rejections.rejectedCommit(req.modelName()).orElse(null));
        return ResponseEntity.ok(body);
    }

    /** Decline a commit: no more offers for it, until the repository has a newer one. */
    @PostMapping("/reject")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<?> reject(
            @RequestBody RemoteCodeRejectionRequestDTO req,
            @RequestAttribute("authContext") AuthContext auth) {
        try {
            rejections.reject(req.modelName(), req.commit(), auth.userId());
        } catch (IllegalArgumentException e) {
            return ResponseEntity.badRequest().body(Map.of("error", e.getMessage()));
        }
        return ResponseEntity.ok(Map.of("commit", req.commit()));
    }
}
