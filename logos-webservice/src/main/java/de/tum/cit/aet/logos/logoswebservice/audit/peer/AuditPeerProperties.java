package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.util.List;

import org.springframework.boot.context.properties.ConfigurationProperties;

/**
 * Settings for an Audit Log that spans Logos. A Logos can serve its deployments to another one, and it can read the
 * deployments of others into its own Audit Log. Both are off until a token is set. {@link AuditPeers} checks the values.
 *
 * @param peerToken the token that another Logos must show to read the deployments of this one
 *                  ({@code LOGOS_AUDIT_PEER_TOKEN}). Empty: this Logos serves nobody.
 * @param peers     the other Logos that this one reads. A slot with no URL is ignored.
 */
@ConfigurationProperties(prefix = "logos.audit")
public record AuditPeerProperties(String peerToken, List<Peer> peers) {

    /**
     * One other Logos.
     *
     * @param url   the address of its management API, such as {@code https://logos-dev.example.org/api}
     * @param token its {@code peerToken}
     */
    public record Peer(String url, String token) {

        @Override
        public String toString() {
            return "Peer[url=" + url + ", token=" + (token == null || token.isBlank() ? "none" : "set") + "]";
        }
    }

    public AuditPeerProperties {
        peerToken = peerToken == null ? "" : peerToken.strip();
        peers = peers == null ? List.of() : List.copyOf(peers);
    }

    @Override
    public String toString() {
        // The tokens must not reach a log.
        return "AuditPeerProperties[peerToken=" + (peerToken.isEmpty() ? "none" : "set") + ", peers=" + peers + "]";
    }
}
