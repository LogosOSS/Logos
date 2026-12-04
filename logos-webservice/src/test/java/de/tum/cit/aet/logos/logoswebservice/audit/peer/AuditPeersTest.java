package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import static org.assertj.core.api.Assertions.assertThat;

import java.util.Arrays;
import java.util.List;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;

class AuditPeersTest {

    private static final String TOKEN = "t".repeat(32);

    @Test
    void aLogosWithoutATokenServesNothing() {
        AuditPeers peers = peers("");

        assertThat(peers.feedEnabled()).isFalse();
        // No token matches, not even an empty one or none at all.
        assertThat(peers.acceptsFeedToken("")).isFalse();
        assertThat(peers.acceptsFeedToken(null)).isFalse();
        assertThat(peers.acceptsFeedToken(TOKEN)).isFalse();
    }

    @Test
    void aTokenThatIsTooShortSwitchesTheFeedOff() {
        String shortToken = "s".repeat(AuditPeers.MIN_TOKEN_LENGTH - 1);

        AuditPeers peers = peers(shortToken);

        assertThat(peers.feedEnabled()).isFalse();
        assertThat(peers.acceptsFeedToken(shortToken)).isFalse();
    }

    @Test
    void onlyTheTokenOfThisLogosIsAccepted() {
        AuditPeers peers = peers(TOKEN);

        assertThat(peers.feedEnabled()).isTrue();
        assertThat(peers.acceptsFeedToken(TOKEN)).isTrue();
        for (String other : new String[] {TOKEN + "x", TOKEN.substring(1), "T".repeat(32), "", " " + TOKEN, null}) {
            assertThat(peers.acceptsFeedToken(other)).as("token %s", other).isFalse();
        }
    }

    @Test
    void anAddressGivesTheNameThatThisLogosShowsAndTheAddressOfItsWebApplication() {
        AuditPeers peers = peers("", peer("https://Logos-Dev.example.org:8443/api/"),
            peer("https://logos-test.example.org"), peer("http://localhost:8080/api"), peer("http://127.0.0.1:9000/api"),
            peer("http://[::1]:9001"));

        assertThat(peers.peers()).extracting(AuditPeers.Peer::label).containsExactly("logos-dev.example.org:8443",
            "logos-test.example.org", "localhost:8080", "127.0.0.1:9000", "[::1]:9001");
        AuditPeers.Peer dev = peers.peers().get(0);
        // The path of the management API stays, without a closing slash. The origin is where the web application is.
        assertThat(dev.base()).hasToString("https://logos-dev.example.org:8443/api");
        assertThat(dev.origin()).isEqualTo("https://logos-dev.example.org:8443");
        assertThat(dev.token()).isEqualTo(TOKEN);
        assertThat(peers.peers().get(1).base()).hasToString("https://logos-test.example.org");
        assertThat(peers.find("localhost:8080")).isPresent();
        assertThat(peers.find("logos-dev.example.org")).isEmpty();
    }

    @ParameterizedTest
    @ValueSource(strings = {
        "http://logos-dev.example.org/api",
        "ftp://logos-dev.example.org/api",
        "https://user:secret@logos-dev.example.org/api",
        "https://logos-dev.example.org/api?x=1",
        "https://logos-dev.example.org/api#top",
        "https:///api",
        "not an address",
        "logos-dev.example.org/api",
        "",
        "   ",
        // Only this machine may use http: a name that merely starts like it may not.
        "http://localhost.example.org/api",
        "http://127.0.0.1.example.org/api",
    })
    void anAddressThatIsNotSafeToSendATokenToIsLeftOut(String url) {
        assertThat(peers("", peer(url)).peers()).isEmpty();
    }

    @Test
    void aTokenThatIsTooShortLeavesTheLogosOut() {
        AuditPeerProperties.Peer weak = new AuditPeerProperties.Peer("https://logos-dev.example.org/api", "short");
        AuditPeerProperties.Peer none = new AuditPeerProperties.Peer("https://logos-test.example.org/api", null);

        assertThat(peers("", weak, none).peers()).isEmpty();
    }

    @Test
    void aLogosIsReadOnceAndTheNameOfThisLogosIsReserved() {
        AuditPeers peers = peers("", peer("https://logos-dev.example.org/api"), peer("https://logos-dev.example.org/other"),
            peer("https://local/api"));

        // Two addresses of one host would make two copies of each deployment under one name.
        assertThat(peers.peers()).extracting(AuditPeers.Peer::label).containsExactly("logos-dev.example.org");
    }

    @Test
    void aTokenNeverReachesAStringThatIsLogged() {
        AuditPeers peers = peers(TOKEN, peer("https://logos-dev.example.org/api"));
        AuditPeerProperties properties = new AuditPeerProperties(TOKEN, List.of(peer("https://logos-dev.example.org/api")));

        assertThat(peers.peers().get(0).toString()).doesNotContain(TOKEN).contains("logos-dev.example.org");
        assertThat(properties.toString()).doesNotContain(TOKEN).contains("logos-dev.example.org");
        assertThat(properties.peers().get(0).toString()).doesNotContain(TOKEN);
    }

    private static AuditPeerProperties.Peer peer(String url) {
        return new AuditPeerProperties.Peer(url, TOKEN);
    }

    private static AuditPeers peers(String served, AuditPeerProperties.Peer... peers) {
        return new AuditPeers(new AuditPeerProperties(served, Arrays.asList(peers)));
    }
}
