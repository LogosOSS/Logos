package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.util.List;

import org.springframework.boot.context.properties.ConfigurationProperties;

/**
 * Settings for an Audit Log that spans environments. An environment can serve its deployments to another one, and it
 * can read the deployments of others into its own Audit Log. Both are off until a token is set. {@link AuditPeers}
 * checks the values.
 *
 * @param peerToken the token that another environment must show to read the deployments of this one
 *                  ({@code LOGOS_AUDIT_PEER_TOKEN}). Empty: this environment serves nobody.
 * @param peers     the other environments that this one reads. A slot with no URL is ignored.
 * @param name      the name of this environment in its own Audit Log, such as Prod ({@code LOGOS_ENVIRONMENT_NAME}).
 *                  Empty: the log shows the host name.
 */
@ConfigurationProperties(prefix = "logos.audit")
public record AuditPeerProperties(String peerToken, List<Peer> peers, String name) {

    /**
     * One other environment.
     *
     * @param url   the address of its management API, such as {@code https://logos-dev.example.org/api}
     * @param token its {@code peerToken}
     * @param name  the name that this environment gives it in the Audit Log, such as Dev. Empty: its host name.
     */
    public record Peer(String url, String token, String name) {

        @Override
        public String toString() {
            String tokenState = token == null || token.isBlank() ? "none" : "set";
            return "Peer[url=" + url + ", token=" + tokenState + ", name=" + name + "]";
        }
    }

    public AuditPeerProperties {
        peerToken = peerToken == null ? "" : peerToken.strip();
        peers = peers == null ? List.of() : List.copyOf(peers);
        name = name == null ? "" : name.strip();
    }

    @Override
    public String toString() {
        // The tokens must not reach a log.
        return "AuditPeerProperties[peerToken=" + (peerToken.isEmpty() ? "none" : "set") + ", peers=" + peers
            + ", name=" + name + "]";
    }
}
