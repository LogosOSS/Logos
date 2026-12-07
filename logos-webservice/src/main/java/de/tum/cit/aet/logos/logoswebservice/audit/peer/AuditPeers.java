package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.net.URI;
import java.net.URISyntaxException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Optional;
import java.util.Set;
import java.util.regex.Pattern;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditEvents;

/**
 * The other environments that this one reads, the token that others show to read this one and the names that the Audit
 * Log shows, checked once at start. A value that is wrong is left out with a warning: an Audit Log that cannot reach
 * another environment must not stop this one from starting.
 *
 * <p>A token is a secret, so it is long. Another environment is reached over https, or over http on this machine for
 * tests. A token is never sent in clear text to another host.
 *
 * <p>A name only changes what the page shows. It comes from the settings of this environment, never from an answer of
 * another one, so that another environment cannot pass itself off as Prod. The copies are kept under the host name, so
 * a new name changes no history.
 */
@Component
public class AuditPeers {

    /** The shortest token that is accepted. {@code openssl rand -hex 32} makes one of 64 characters. */
    static final int MIN_TOKEN_LENGTH = 24;

    /**
     * A bearer token as RFC 6750 defines it. The token goes into the Authorization header. The HTTP client of the JDK
     * refuses a header value with a line break or a character outside Latin-1, and its error holds the whole header.
     */
    private static final Pattern BEARER_TOKEN = Pattern.compile("[A-Za-z0-9._~+/-]+=*");
    private static final String BEARER_TOKEN_RULE = "A-Z, a-z, 0-9 and - . _ ~ + / only, = only at the end";

    /** The longest name of an environment, such as Prod. */
    static final int MAX_NAME_LENGTH = 40;

    private static final Logger log = LoggerFactory.getLogger(AuditPeers.class);
    private static final Set<String> LOOPBACK = Set.of("localhost", "127.0.0.1", "[::1]");

    /**
     * One other environment.
     *
     * @param label  its host name, with the port if there is one. Rows that are copied from it carry this label, never
     *               a name that it sent itself.
     * @param name   the name that the settings of this environment give it, such as Dev, or null: then the page shows
     *               the label
     * @param base   the address of its management API, without a trailing slash
     * @param origin where its web application is, to link to a deployment there
     * @param token  the token to show it
     */
    public record Peer(String label, String name, URI base, String origin, String token) {

        @Override
        public String toString() {
            return "Peer[label=" + label + ", name=" + name + ", base=" + base + "]";
        }
    }

    private final String feedToken;
    private final byte[] feedTokenDigest;
    private final List<Peer> peers;
    private final String name;

    public AuditPeers(AuditPeerProperties properties) {
        String served = properties.peerToken();
        if (!served.isEmpty() && served.length() < MIN_TOKEN_LENGTH) {
            log.warn("LOGOS_AUDIT_PEER_TOKEN is shorter than {} characters. This environment serves no deployments to"
                + " others.", MIN_TOKEN_LENGTH);
            served = "";
        } else if (!served.isEmpty() && !BEARER_TOKEN.matcher(served).matches()) {
            log.warn("LOGOS_AUDIT_PEER_TOKEN holds a character that a bearer token cannot have ({}). This environment"
                + " serves no deployments to others.", BEARER_TOKEN_RULE);
            served = "";
        }
        this.feedToken = served;
        this.feedTokenDigest = digest(served);
        this.name = validName(properties.name(), "LOGOS_ENVIRONMENT_NAME");
        // Two environments with one name would put the deployments of one under the name of the other.
        Set<String> names = new HashSet<>();
        if (name != null) {
            names.add(name.toLowerCase(Locale.ROOT));
        }
        List<Peer> valid = new ArrayList<>();
        for (AuditPeerProperties.Peer raw : properties.peers()) {
            parse(raw).filter(peer -> valid.stream().noneMatch(other -> other.label().equals(peer.label())))
                .map(peer -> uniqueName(peer, names))
                .ifPresent(valid::add);
        }
        this.peers = List.copyOf(valid);
    }

    /** Whether this environment serves its deployments to other environments. */
    public boolean feedEnabled() {
        return !feedToken.isEmpty();
    }

    /** The name of this environment in its Audit Log, such as Prod, or null if none is set. */
    public String name() {
        return name;
    }

    /**
     * Whether the token that another environment showed is the one of this environment. The comparison takes the same
     * time for any token.
     */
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
        if (!BEARER_TOKEN.matcher(token).matches()) {
            return skip(url, "its token holds a character that a bearer token cannot have (" + BEARER_TOKEN_RULE + ")");
        }
        String label = host.toLowerCase(Locale.ROOT) + (uri.getPort() == -1 ? "" : ":" + uri.getPort());
        if (AuditEvents.LOCAL.equals(label)) {
            return skip(url, "its name is reserved");
        }
        // The authority holds only the host and the port: an address with a user name was left out above.
        String origin = uri.getScheme().toLowerCase(Locale.ROOT) + "://" + uri.getRawAuthority().toLowerCase(Locale.ROOT);
        String path = withoutClosingSlashes(uri.getRawPath() == null ? "" : uri.getRawPath());
        String name = validName(raw.name(), "The name of the environment at " + label);
        return Optional.of(new Peer(label, name, URI.create(origin + path), origin, token));
    }

    private static Optional<Peer> skip(String url, String reason) {
        log.warn("The Audit Log does not read the environment at {}: {}.", hostOf(url), reason);
        return Optional.empty();
    }

    /** The path without its closing slashes: a loop, as the pattern {@code /+$} backtracks on long runs of slashes. */
    private static String withoutClosingSlashes(String path) {
        int end = path.length();
        while (end > 0 && path.charAt(end - 1) == '/') {
            end--;
        }
        return path.substring(0, end);
    }

    /** A name that is empty, too long or holds a control character is no name: the page shows the host name instead. */
    private static String validName(String raw, String setting) {
        String name = raw == null ? "" : raw.strip();
        if (name.isEmpty()) {
            return null;
        }
        if (name.length() > MAX_NAME_LENGTH || name.chars().anyMatch(Character::isISOControl)) {
            log.warn("{} is longer than {} characters or holds a control character. The Audit Log shows the host name.",
                setting, MAX_NAME_LENGTH);
            return null;
        }
        return name;
    }

    /** The first environment keeps a name; a later one with the same name, in any case, is shown by its host name. */
    private static Peer uniqueName(Peer peer, Set<String> names) {
        if (peer.name() == null || names.add(peer.name().toLowerCase(Locale.ROOT))) {
            return peer;
        }
        log.warn("Another environment is already named {}. The Audit Log shows the environment at {} by its host name.",
            peer.name(), peer.label());
        return new Peer(peer.label(), null, peer.base(), peer.origin(), peer.token());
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
