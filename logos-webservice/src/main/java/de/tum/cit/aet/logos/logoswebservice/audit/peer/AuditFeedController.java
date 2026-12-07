package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.time.Instant;
import java.util.Locale;
import java.util.Map;

import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatus;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RequestHeader;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.web.server.ResponseStatusException;

/**
 * The deployments of this environment for another environment, which keeps a copy of them in its Audit Log. The caller
 * is not a user: it shows the token of this environment ({@code LOGOS_AUDIT_PEER_TOKEN}), which is not a JWT, so the
 * security chain lets the path through and the token is checked here. An environment without a token has no feed and
 * answers 404 to everyone.
 */
@RestController
@RequestMapping("/admin/audit-feed")
public class AuditFeedController {

    private static final int MAX_LIMIT = 500;
    private static final String BEARER = "bearer ";

    private final AuditPeers peers;
    private final AuditFeedService feed;

    public AuditFeedController(AuditPeers peers, AuditFeedService feed) {
        this.peers = peers;
        this.feed = feed;
    }

    @GetMapping("/deployments")
    public ResponseEntity<?> deployments(
            @RequestHeader(name = HttpHeaders.AUTHORIZATION, required = false) String authorization,
            @RequestParam(name = "since", required = false) Instant since,
            @RequestParam(name = "cursor", required = false) String cursor,
            @RequestParam(name = "limit", defaultValue = "200") int limit) {
        if (!peers.feedEnabled()) {
            throw new ResponseStatusException(HttpStatus.NOT_FOUND);
        }
        if (!peers.acceptsFeedToken(bearerToken(authorization))) {
            return ResponseEntity.status(HttpStatus.UNAUTHORIZED).body(Map.of("detail", "Invalid or missing bearer token"));
        }
        if (limit < 1 || limit > MAX_LIMIT) {
            throw invalid();
        }
        AuditFeed.Cursor position = null;
        if (cursor != null) {
            try {
                position = AuditFeed.Cursor.parse(cursor);
            } catch (IllegalArgumentException e) {
                throw invalid();
            }
        }
        return ResponseEntity.ok(feed.list(since, position, limit));
    }

    private static String bearerToken(String authorization) {
        if (authorization == null || !authorization.toLowerCase(Locale.ROOT).startsWith(BEARER)) {
            return null;
        }
        return authorization.substring(BEARER.length()).strip();
    }

    private static ResponseStatusException invalid() {
        return new ResponseStatusException(HttpStatus.BAD_REQUEST, "Invalid cursor or limit (1–" + MAX_LIMIT + ")");
    }
}
