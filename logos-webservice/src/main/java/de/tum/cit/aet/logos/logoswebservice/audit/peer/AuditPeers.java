package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.net.URI;
import java.net.URISyntaxException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;
import java.util.Optional;
import java.util.Set;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditEvents;

/**
 * The other Logos that this one reads, and the token that others show to read this one, checked once at start. A value
 * that is wrong is left out with a warning: an Audit Log that cannot reach a peer must not stop the Logos from starting.
 *
 * <p>A token is a secret, so it is long. A peer is reached over https, or over http on this machine for tests. A
 * token is never sent in clear text to another host.
 */
@Component
public class AuditPeers {

    /** The shortest token that is accepted. {@code openssl rand -hex 32} makes one of 64 characters. */
    static final int MIN_TOKEN_LENGTH = 24;

    private static final Logger log = LoggerFactory.getLogger(AuditPeers.class);
    private static final Set<String> LOOPBACK = Set.of("localhost", "127.0.0.1", "[::1]");

    /**
     * One other Logos.
     *
     * @param label  what this Logos calls it: its host name, with the port if there is one. Rows that are copied from it
     *               carry this label, never a name that it sent itself.
     * @param base   the address of its management API, without a trailing slash
     * @param origin where its web application is, to link to a deployment there
     * @param token  the token to show it
     */
    public record Peer(String label, URI base, String origin, String token) {

        @Override
        public String toString() {
            return "Peer[label=" + label + ", base=" + base + "]";
        }
    }

    private final String feedToken;
    private final byte[] feedTokenDigest;
    private final List<Peer> peers;

    public AuditPeers(AuditPeerProperties properties) {
        String served = properties.peerToken();
        if (!served.isEmpty() && served.length() < MIN_TOKEN_LENGTH) {
            log.warn("LOGOS_AUDIT_PEER_TOKEN is shorter than {} characters. This Logos serves no deployments to others.",
                MIN_TOKEN_LENGTH);
            served = "";
        }
        this.feedToken = served;
        this.feedTokenDigest = digest(served);
        List<Peer> valid = new ArrayList<>();
        for (AuditPeerProperties.Peer raw : properties.peers()) {
            parse(raw).filter(peer -> valid.stream().noneMatch(other -> other.label().equals(peer.label())))
                .ifPresent(valid::add);
        }
        this.peers = List.copyOf(valid);
    }

    /** Whether this Logos serves its deployments to other Logos. */
    public boolean feedEnabled() {
        return !feedToken.isEmpty();
    }

    /** Whether the token that another Logos showed is the one of this Logos. The comparison takes the same time for any token. */
    public boolean acceptsFeedToken(String presented) {
        return feedEnabled() && presented != null && MessageDigest.isEqual(feedTokenDigest, digest(presented));
    }

    public List<Peer> peers() {
        return peers;
    }

    public Optional<Peer> find(String label) {
        return peers.stream().filter(peer -> peer.label().equals(label)).findFirst();
    }

    private static Optional<Peer> parse(AuditPeerProperties.Peer raw) {
        String url = raw.url() == null ? "" : raw.url().strip();
        if (url.isEmpty()) {
            return Optional.empty();
        }
        String token = raw.token() == null ? "" : raw.token().strip();
        URI uri;
        try {
            uri = new URI(url);
        } catch (URISyntaxException e) {
            return skip(url, "it is not an address");
        }
        String host = uri.getHost();
        if (host == null || uri.getRawUserInfo() != null || uri.getRawQuery() != null || uri.getRawFragment() != null) {
            return skip(url, "it must be a plain address: scheme, host and path");
        }
        boolean https = "https".equalsIgnoreCase(uri.getScheme());
        boolean loopback = "http".equalsIgnoreCase(uri.getScheme()) && LOOPBACK.contains(host.toLowerCase(Locale.ROOT));
        if (!https && !loopback) {
            return skip(url, "it must use https");
        }
        if (token.length() < MIN_TOKEN_LENGTH) {
            return skip(url, "its token is shorter than " + MIN_TOKEN_LENGTH + " characters");
        }
        String label = host.toLowerCase(Locale.ROOT) + (uri.getPort() == -1 ? "" : ":" + uri.getPort());
        if (AuditEvents.LOCAL.equals(label)) {
            return skip(url, "its name is reserved");
        }
        // The authority holds only the host and the port: an address with a user name was left out above.
        String origin = uri.getScheme().toLowerCase(Locale.ROOT) + "://" + uri.getRawAuthority().toLowerCase(Locale.ROOT);
        String path = uri.getRawPath() == null ? "" : uri.getRawPath().replaceAll("/+$", "");
        return Optional.of(new Peer(label, URI.create(origin + path), origin, token));
    }

    private static Optional<Peer> skip(String url, String reason) {
        log.warn("The Audit Log does not read the Logos at {}: {}.", hostOf(url), reason);
        return Optional.empty();
    }

    /** Only the host of an address goes to the log: a user name, a password or a query in it must not. */
    private static String hostOf(String url) {
        try {
            String host = new URI(url).getHost();
            return host == null ? "(not an address)" : host;
        } catch (URISyntaxException e) {
            return "(not an address)";
        }
    }

    private static byte[] digest(String text) {
        try {
            return MessageDigest.getInstance("SHA-256").digest(text.getBytes(StandardCharsets.UTF_8));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }
}
