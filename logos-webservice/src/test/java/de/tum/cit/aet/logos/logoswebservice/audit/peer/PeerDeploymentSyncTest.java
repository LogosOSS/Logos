package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import static de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures.SHA;
import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.assertj.core.groups.Tuple.tuple;

import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.sql.Timestamp;
import java.time.Clock;
import java.time.Instant;
import java.time.ZoneOffset;
import java.util.Arrays;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.function.Function;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ArrayNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import com.sun.net.httpserver.HttpServer;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.audit.AuditFixtures;

/**
 * The copy of the deployments of another environment, against a small server on this machine that answers as the other
 * environment would. The settings of the application have no other environment, so the scheduled read never runs here;
 * each test reads by hand, at a time that it sets.
 */
@SpringBootTest
@AutoConfigureMockMvc
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.auth.roles.logos-admin=itg-admin",
    "logos.auth.roles.app-admin=chair-member",
    "logos.auth.sync-debounce-minutes=5"
})
class PeerDeploymentSyncTest {

    private static final String TOKEN = "peer-token-of-the-other-logos-0123456";
    private static final Instant NOW = Instant.parse("2026-12-04T12:00:00Z");
    private static final Instant T0 = Instant.parse("2026-12-04T08:00:00Z");
    private static final Instant T1 = Instant.parse("2026-12-04T09:00:00Z");
    private static final Instant T2 = Instant.parse("2026-12-04T10:00:00Z");

    /** What the small server answers. */
    private record Reply(int status, String body, Map<String, String> headers) {

        static Reply ok(String body) {
            return new Reply(200, body, Map.of());
        }

        static Reply status(int status) {
            return new Reply(status, "", Map.of());
        }
    }

    @Autowired JdbcTemplate jdbc;
    @Autowired PeerDeploymentStore store;
    @Autowired ObjectMapper json;
    @MockitoBean JwtDecoder jwtDecoder;

    private HttpServer server;
    private final List<String> requests = new CopyOnWriteArrayList<>();
    private final List<String> authorizations = new CopyOnWriteArrayList<>();
    private volatile Function<String, Reply> script = target -> Reply.ok(page(null));
    private AuditPeers.Peer peer;
    private PeerDeploymentSync sync;

    @BeforeEach
    void startTheOtherEnvironment() throws IOException {
        AuditFixtures.clearDeployments(jdbc);
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/", exchange -> {
            String target = exchange.getRequestURI().toString();
            requests.add(target);
            authorizations.add(exchange.getRequestHeaders().getFirst("Authorization"));
            Reply reply = script.apply(target);
            byte[] body = reply.body().getBytes(StandardCharsets.UTF_8);
            exchange.getResponseHeaders().add("Content-Type", "application/json");
            reply.headers().forEach((name, value) -> exchange.getResponseHeaders().add(name, value));
            exchange.sendResponseHeaders(reply.status(), body.length == 0 ? -1 : body.length);
            if (body.length > 0) {
                try (OutputStream out = exchange.getResponseBody()) {
                    out.write(body);
                }
            }
            exchange.close();
        });
        server.start();
        AuditPeers peers = peersOf(url());
        peer = peers.peers().get(0);
        sync = new PeerDeploymentSync(peers, new PeerDeploymentClient(json), store);
    }

    @AfterEach
    void stopTheOtherEnvironment() {
        try {
            server.stop(0);
        } catch (RuntimeException alreadyStopped) {
            // A test that took the other environment down has stopped it.
        }
        AuditFixtures.clearDeployments(jdbc);
    }

    // ------------------------------------------------------------------ what is read and kept

    @Test
    void aFirstReadKeepsEveryPageAndFollowsTheCursor() {
        UUID b = UUID.randomUUID();
        ObjectNode first = entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0.plusSeconds(60), T0.plusSeconds(60));
        ObjectNode second = entry(b, 2, "succeeded", "Casey Test", T1, T1.plusSeconds(60), T1.plusSeconds(60));
        ObjectNode third = entry(UUID.randomUUID(), 3, "running", "Robin Test", T2, null, T2);
        String next = new AuditFeed.Cursor(T1.plusSeconds(60), b).encode();
        script = target -> target.contains("cursor=") ? Reply.ok(page(null, third)) : Reply.ok(page(next, first, second));

        readAt(NOW);

        assertThat(requests).hasSize(2);
        assertThat(requests.get(0)).startsWith("/api/admin/audit-feed/deployments?").contains("limit=200")
            .doesNotContain("since=").doesNotContain("cursor=");
        assertThat(requests.get(1)).contains("cursor=" + next);
        assertThat(authorizations).containsOnly("Bearer " + TOKEN);
        assertThat(copies()).isEqualTo(3);
        assertThat(copy(1).get("peer")).isEqualTo(peer.label());
        assertThat(copy(3).get("status")).isEqualTo("running");
        assertThat(copy(3).get("finished_at")).isNull();
        PeerDeploymentStore.SyncState state = state();
        assertThat(state.watermark()).isEqualTo(T2);
        assertThat(state.lastAttemptAt()).isEqualTo(NOW);
        assertThat(state.lastSuccessAt()).isEqualTo(NOW);
        assertThat(state.lastError()).isNull();
    }

    @Test
    void aLaterReadStartsFiveMinutesBeforeTheWatermarkAndWritesNothingTwice() {
        ObjectNode first = entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0, T0);
        ObjectNode second = entry(UUID.randomUUID(), 2, "succeeded", "Casey Test", T1, T1, T1);
        script = target -> Reply.ok(page(null, first, second));
        readAt(NOW);
        requests.clear();

        readAt(NOW.plusSeconds(60));

        // A deployment is committed a little after the time that it carries, so a read goes back before the watermark.
        assertThat(since(requests.get(0))).isEqualTo(T1.minusSeconds(300));
        assertThat(copies()).isEqualTo(2);
        assertThat(state().lastSuccessAt()).isEqualTo(NOW.plusSeconds(60));
    }

    @Test
    void aDeploymentThatWasReadBeforeKeepsWhatItRecordedAtItsStart() {
        UUID id = UUID.randomUUID();
        script = target -> Reply.ok(page(null, entry(id, 7, "running", "Casey Test", T1, null, T1)));
        readAt(NOW);

        // The other environment now says something else about who started it, when and with what.
        ObjectNode rewritten = entry(id, 99, "succeeded", "Someone Else", T0, T2, T2);
        rewritten.put("tag", "1.0.2");
        script = target -> Reply.ok(page(null, rewritten));
        readAt(NOW.plusSeconds(60));

        assertThat(copies()).isEqualTo(1);
        Map<String, Object> row = copy(7);
        assertThat(row.get("initiator")).isEqualTo("Casey Test");
        assertThat(row.get("tag")).isEqualTo(SHA);
        assertThat(instant(row, "created_at")).isEqualTo(T1);
        // The outcome follows the other environment.
        assertThat(row.get("status")).isEqualTo("succeeded");
        assertThat(instant(row, "finished_at")).isEqualTo(T2);
    }

    @Test
    void aReportThatComesLateChangesTheOutcomeOfACopy() {
        UUID id = UUID.randomUUID();
        ObjectNode timedOut = entry(id, 7, "failed", "Casey Test", T1, T1.plusSeconds(1800), T1.plusSeconds(1800));
        timedOut.put("failure", "timed_out").put("failed_deployer", "worker-a").put("failure_message", "Timed out");
        script = target -> Reply.ok(page(null, timedOut));
        readAt(NOW);
        assertThat(copy(7).get("failure")).isEqualTo("timed_out");

        // The deployer reported at last, and the plan turned into one that succeeded.
        script = target -> Reply.ok(page(null, entry(id, 7, "succeeded", "Casey Test", T1, T2, T2)));
        readAt(NOW.plusSeconds(60));

        Map<String, Object> row = copy(7);
        assertThat(row.get("status")).isEqualTo("succeeded");
        assertThat(row.get("failure")).isNull();
        assertThat(row.get("failed_deployer")).isNull();
        assertThat(row.get("failure_message")).isNull();
    }

    @Test
    void anAnswerThatIsOlderThanTheCopyDoesNotChangeIt() {
        UUID id = UUID.randomUUID();
        PeerDeployment ended =
            new PeerDeployment(id, 7, SHA, "succeeded", "Casey Test", null, null, null, null, T1, T2, T2);
        PeerDeployment running =
            new PeerDeployment(id, 7, SHA, "running", "Casey Test", null, null, null, null, T1, null, T1);

        // Two copies of the web service read the environment at the same time, and the newer answer is saved first.
        store.save(peer.label(), List.of(ended), T2);
        store.save(peer.label(), List.of(running), T1);

        Map<String, Object> row = copy(7);
        assertThat(row.get("status")).isEqualTo("succeeded");
        assertThat(instant(row, "finished_at")).isEqualTo(T2);
        assertThat(instant(row, "last_activity_at")).isEqualTo(T2);
    }

    // ------------------------------------------------------------------ what is not trusted

    @Test
    void timesInTheFutureAreCutToTheTimeOfThisEnvironment() {
        Instant future = NOW.plusSeconds(365L * 24 * 3600);
        script = target -> Reply.ok(page(null, entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", future, future,
            future)));

        readAt(NOW);

        // An entry from the future would stay at the top of the log, and a watermark from the future would hide the
        // deployments that follow.
        Map<String, Object> row = copy(1);
        assertThat(instant(row, "created_at")).isEqualTo(NOW);
        assertThat(instant(row, "finished_at")).isEqualTo(NOW);
        assertThat(state().watermark()).isEqualTo(NOW);
    }

    @Test
    void entriesThatAreNotValidAreLeftOutAndTheRestIsKept() {
        ObjectNode good = entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0, T0);
        ObjectNode unknownStatus = entry(UUID.randomUUID(), 2, "exploded", "Casey Test", T1, T1, T1);
        ObjectNode noId = entry(UUID.randomUUID(), 3, "succeeded", "Casey Test", T1, T1, T1);
        noId.put("id", "x");
        script = target -> Reply.ok(page(null, unknownStatus, good, noId));

        readAt(NOW);

        assertThat(copies()).isEqualTo(1);
        assertThat(state().lastError()).isNull();
        assertThat(state().watermark()).isEqualTo(T0);
    }

    @Test
    void aRedirectIsNotFollowedSoTheTokenGoesNowhereElse() {
        script = target -> target.startsWith("/api/") ? new Reply(302, "", Map.of("Location", "/elsewhere")) : Reply.ok("{}");

        readAt(NOW);

        assertThat(requests).hasSize(1).noneMatch(request -> request.startsWith("/elsewhere"));
        assertThat(state().lastError()).isEqualTo("The other environment answered 302.");
    }

    @ParameterizedTest
    @ValueSource(strings = {"first-half-of-the-token\nsecond-half", "first-half-of-the-token\u2013second-half",
        "first-half-of-the-token\u200bsecond-half"})
    void aTokenThatCannotGoIntoAHeaderFailsWithAMessageThatHoldsNoToken(String token) {
        // The settings leave such a token out. The client does not count on it: the error of the HTTP client of the
        // JDK holds the whole header.
        AuditPeers.Peer broken = new AuditPeers.Peer(peer.label(), null, peer.base(), peer.origin(), token);

        assertThatThrownBy(() -> new PeerDeploymentClient(json).fetch(broken, null, null, 10))
            .isInstanceOf(PeerDeploymentClient.PeerException.class)
            .hasMessage("The request to the other environment could not be made.")
            .hasNoCause();
        assertThat(requests).isEmpty();
    }

    @Test
    void anAnswerThatIsTooLargeIsRefused() {
        script = target -> Reply.ok("x".repeat(PeerDeploymentClient.MAX_BODY_BYTES + 1));

        readAt(NOW);

        assertThat(copies()).isZero();
        assertThat(state().lastError()).isEqualTo("The answer was too large.");
    }

    @ParameterizedTest
    @ValueSource(strings = {"<html>sorry</html>", "[]", "{}", "{\"deployments\":\"x\"}", "{\"deployments\":{}}",
        "{\"deployments\":[],\"next_cursor\":\"../../x\"}", ""})
    void anAnswerThatIsNotAPageOfTheFeedIsRefused(String body) {
        script = target -> Reply.ok(body);

        readAt(NOW);

        assertThat(copies()).isZero();
        assertThat(state().lastError()).isEqualTo("The answer was not valid.");
    }

    @Test
    void moreEntriesThanWereAskedForAreRefused() {
        ObjectNode[] entries = new ObjectNode[PeerDeploymentSync.PAGE_SIZE + 1];
        for (int index = 0; index < entries.length; index++) {
            entries[index] = entry(UUID.randomUUID(), index + 1, "succeeded", "Casey Test", T0, T0, T0);
        }
        script = target -> Reply.ok(page(null, entries));

        readAt(NOW);

        assertThat(copies()).isZero();
        assertThat(state().lastError()).isEqualTo("The answer was not valid.");
    }

    // ------------------------------------------------------------------ what happens when it goes wrong

    @ParameterizedTest
    @CsvSource(delimiter = '|', value = {
        "401|The other environment refused the token (401).",
        "403|The other environment refused the token (403).",
        "404|The other environment has no audit feed (404).",
        "429|The other environment answered 429.",
        "500|The other environment failed (500).",
        "503|The other environment failed (503).",
        "302|The other environment answered 302."})
    void anEnvironmentThatAnswersWithAnErrorKeepsItsCopyAndShowsWhy(int status, String message) {
        script = target -> Reply.ok(page(null, entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0, T0)));
        readAt(NOW);

        script = target -> Reply.status(status);
        readAt(NOW.plusSeconds(60));

        assertThat(copies()).isEqualTo(1);
        PeerDeploymentStore.SyncState failed = state();
        assertThat(failed.lastError()).isEqualTo(message).doesNotContain(TOKEN);
        assertThat(failed.lastAttemptAt()).isEqualTo(NOW.plusSeconds(60));
        assertThat(failed.lastSuccessAt()).isEqualTo(NOW);
        assertThat(failed.watermark()).isEqualTo(T0);

        // The next read that goes through clears the error.
        script = target -> Reply.ok(page(null));
        readAt(NOW.plusSeconds(120));
        assertThat(state().lastError()).isNull();
        assertThat(state().lastSuccessAt()).isEqualTo(NOW.plusSeconds(120));
    }

    @Test
    void anEnvironmentThatIsDownKeepsItsCopyAndShowsWhy() {
        script = target -> Reply.ok(page(null, entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0, T0)));
        readAt(NOW);
        server.stop(0);

        readAt(NOW.plusSeconds(60));

        assertThat(copies()).isEqualTo(1);
        assertThat(state().lastError()).isEqualTo("No answer from the other environment.").doesNotContain(TOKEN);
        assertThat(state().lastSuccessAt()).isEqualTo(NOW);
    }

    @Test
    void aReadThatBreaksOffGoesOnFromTheLastPageThatWasKept() {
        UUID b = UUID.randomUUID();
        ObjectNode first = entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0, T0);
        ObjectNode second = entry(b, 2, "succeeded", "Casey Test", T1, T1, T1);
        String next = new AuditFeed.Cursor(T1, b).encode();
        script = target -> target.contains("cursor=") ? Reply.status(500) : Reply.ok(page(next, first, second));

        readAt(NOW);

        assertThat(copies()).isEqualTo(2);
        assertThat(state().watermark()).isEqualTo(T1);
        assertThat(state().lastError()).isEqualTo("The other environment failed (500).");
        requests.clear();
        ObjectNode third = entry(UUID.randomUUID(), 3, "succeeded", "Casey Test", T2, T2, T2);
        script = target -> Reply.ok(page(null, third));

        readAt(NOW.plusSeconds(60));

        // Nothing is read again from the start: the first page counted.
        assertThat(since(requests.get(0))).isEqualTo(T1.minusSeconds(300));
        assertThat(copies()).isEqualTo(3);
        assertThat(state().lastError()).isNull();
    }

    @Test
    void anEnvironmentThatNeverEndsItsPagesIsCutOff() {
        String next = new AuditFeed.Cursor(T0, UUID.randomUUID()).encode();
        script = target -> Reply.ok(page(next));

        readAt(NOW);

        assertThat(requests).hasSize(PeerDeploymentSync.MAX_PAGES);
        assertThat(state().lastError()).isNull();
    }

    @Test
    void anEnvironmentThatFailsDoesNotHoldUpTheNext() {
        script = target -> Reply.ok(page(null, entry(UUID.randomUUID(), 1, "succeeded", "Casey Test", T0, T0, T0)));
        // Nothing listens at port 1 of this machine.
        AuditPeers both = peersOf("http://127.0.0.1:1/api", url());
        PeerDeploymentSync twice = new PeerDeploymentSync(both, new PeerDeploymentClient(json), store);
        twice.setClock(Clock.fixed(NOW, ZoneOffset.UTC));

        twice.run();

        assertThat(copies()).isEqualTo(1);
        assertThat(store.states()).extracting(PeerDeploymentStore.SyncState::peer, PeerDeploymentStore.SyncState::lastError)
            .containsExactlyInAnyOrder(
                tuple("127.0.0.1:1", "No answer from the other environment."),
                tuple(peer.label(), null));
    }

    @Test
    void withoutAnotherEnvironmentNothingIsAskedAndNothingIsKept() {
        PeerDeploymentSync alone = new PeerDeploymentSync(peersOf(), new PeerDeploymentClient(json), store);

        alone.run();

        assertThat(requests).isEmpty();
        assertThat(store.states()).isEmpty();
    }

    // ------------------------------------------------------------------ helpers

    private void readAt(Instant now) {
        sync.setClock(Clock.fixed(now, ZoneOffset.UTC));
        sync.run();
    }

    private String url() {
        return "http://127.0.0.1:" + server.getAddress().getPort() + "/api";
    }

    private static AuditPeers peersOf(String... urls) {
        List<AuditPeerProperties.Peer> peers = Arrays.stream(urls)
            .map(url -> new AuditPeerProperties.Peer(url, TOKEN, null)).toList();
        return new AuditPeers(new AuditPeerProperties("", peers, null));
    }

    private ObjectNode entry(UUID id, long number, String status, String initiator, Instant created, Instant finished,
                             Instant activity) {
        ObjectNode node = json.createObjectNode();
        node.put("id", id.toString());
        node.put("number", number);
        node.put("tag", SHA);
        node.put("status", status);
        node.put("initiator", initiator);
        node.putNull("abandoned_by");
        node.putNull("failure");
        node.putNull("failed_deployer");
        node.putNull("failure_message");
        node.put("created_at", created.toString());
        if (finished == null) {
            node.putNull("finished_at");
        } else {
            node.put("finished_at", finished.toString());
        }
        node.put("last_activity_at", activity.toString());
        return node;
    }

    private String page(String next, ObjectNode... entries) {
        ObjectNode root = json.createObjectNode();
        ArrayNode list = root.putArray("deployments");
        for (ObjectNode entry : entries) {
            list.add(entry);
        }
        if (next == null) {
            root.putNull("next_cursor");
        } else {
            root.put("next_cursor", next);
        }
        return root.toString();
    }

    private int copies() {
        return jdbc.queryForObject("SELECT count(*) FROM peer_deployments", Integer.class);
    }

    private Map<String, Object> copy(long number) {
        return jdbc.queryForMap("SELECT * FROM peer_deployments WHERE number = ?", number);
    }

    private PeerDeploymentStore.SyncState state() {
        return store.states().stream().filter(state -> state.peer().equals(peer.label())).findFirst().orElseThrow();
    }

    private static Instant instant(Map<String, Object> row, String column) {
        Object value = row.get(column);
        return value == null ? null : ((Timestamp) value).toInstant();
    }

    /** The {@code since} of a request, which is the point where the read starts. */
    private static Instant since(String request) {
        Matcher matcher = Pattern.compile("since=([^&]+)").matcher(request);
        assertThat(matcher.find()).as(request).isTrue();
        return Instant.parse(URLDecoder.decode(matcher.group(1), StandardCharsets.UTF_8));
    }
}
