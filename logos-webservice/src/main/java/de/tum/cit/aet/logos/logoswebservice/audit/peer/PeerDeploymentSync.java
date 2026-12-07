package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Optional;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;

import com.fasterxml.jackson.databind.JsonNode;

/**
 * Keeps a copy of the deployments of the other environments in the Audit Log. Each minute it asks each of them for the
 * deployments that changed since the last read, and stores them. Nothing happens if no other environment is set.
 *
 * <p>The pages go from the oldest change to the newest, and the place where the last page ended is stored with the page.
 * A read that fails half way, or that is cut off after {@link #MAX_PAGES}, goes on from there at the next turn. A read
 * starts {@link #OVERLAP} before that place, because a deployment is committed a little after the time it carries. What
 * is read twice is written once. Several copies of the webservice may read at the same time for the same reason.
 *
 * <p>An environment that cannot be reached leaves its earlier copy as it is and shows the reason in the Audit Log. One
 * environment that fails does not hold up the next.
 */
@Component
public class PeerDeploymentSync {

    static final int PAGE_SIZE = 200;
    static final int MAX_PAGES = 50;
    static final Duration OVERLAP = Duration.ofMinutes(5);

    private static final Logger log = LoggerFactory.getLogger(PeerDeploymentSync.class);

    private final AuditPeers peers;
    private final PeerDeploymentClient client;
    private final PeerDeploymentStore store;
    private Clock clock = Clock.systemUTC();

    public PeerDeploymentSync(AuditPeers peers, PeerDeploymentClient client, PeerDeploymentStore store) {
        this.peers = peers;
        this.client = client;
        this.store = store;
    }

    /** For tests. */
    void setClock(Clock clock) {
        this.clock = clock;
    }

    @Scheduled(scheduler = "auditPeerScheduler",
               initialDelayString = "${logos.audit.sync-initial-delay:PT30S}",
               fixedDelayString = "${logos.audit.sync-interval:PT1M}")
    public void run() {
        for (AuditPeers.Peer peer : peers.peers()) {
            sync(peer);
        }
    }

    /** Reads one environment. It does not throw: what went wrong is stored for the Audit Log. */
    void sync(AuditPeers.Peer peer) {
        Instant started = clock.instant();
        try {
            readNewDeployments(peer);
            store.recordSuccess(peer.label(), started);
        } catch (PeerDeploymentClient.PeerException e) {
            log.warn("The Audit Log could not read the environment at {}: {}", peer.label(), e.getMessage());
            fail(peer, started, e.getMessage());
        } catch (RuntimeException e) {
            log.warn("The Audit Log could not keep the deployments of the environment at {}", peer.label(), e);
            fail(peer, started, "The deployments could not be kept.");
        }
    }

    private void readNewDeployments(AuditPeers.Peer peer) {
        Optional<Instant> watermark = store.watermark(peer.label());
        Instant since = watermark.map(time -> time.minus(OVERLAP)).orElse(null);
        String cursor = null;
        for (int page = 0; page < MAX_PAGES; page++) {
            PeerDeploymentClient.Page answer = client.fetch(peer, since, cursor, PAGE_SIZE);
            Instant now = clock.instant();
            List<PeerDeployment> valid = new ArrayList<>(answer.deployments().size());
            for (JsonNode node : answer.deployments()) {
                PeerDeployment.parse(node, now).ifPresent(valid::add);
            }
            if (valid.size() < answer.deployments().size()) {
                log.warn("The environment at {} sent {} deployment(s) that are not valid. They are left out.",
                    peer.label(), answer.deployments().size() - valid.size());
            }
            // The pages go from the oldest change to the newest, so the newest change of a page marks how far the copy is.
            Instant newest = valid.stream().map(PeerDeployment::lastActivityAt).max(Instant::compareTo).orElse(null);
            store.save(peer.label(), valid, newest);
            if (answer.nextCursor() == null) {
                return;
            }
            cursor = answer.nextCursor();
        }
    }

    private void fail(AuditPeers.Peer peer, Instant at, String error) {
        try {
            store.recordFailure(peer.label(), at, error);
        } catch (RuntimeException e) {
            log.warn("The Audit Log could not store the state of the environment at {}", peer.label(), e);
        }
    }
}
