package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import static org.assertj.core.api.Assertions.assertThat;

import java.time.Instant;
import java.util.UUID;

import org.junit.jupiter.api.Test;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;

/**
 * What a Logos takes over from another one. The other one can run code that nobody reviewed, so each value is checked
 * and nothing that does not fit is kept.
 */
class PeerDeploymentTest {

    private static final ObjectMapper JSON = new ObjectMapper();
    private static final Instant NOW = Instant.parse("2026-12-04T12:00:00Z");
    private static final String SHA = "b15c83c4bfde4bc9188e32afdb1b706e56f526e0";

    @Test
    void aDeploymentIsTakenOverWithItsOutcome() {
        UUID id = UUID.randomUUID();
        ObjectNode node = valid(id)
            .put("abandoned_by", "Robin Test")
            .put("failure", "pull_failed")
            .put("failed_deployer", "worker-a")
            .put("failure_message", "the pull failed");

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.remoteId()).isEqualTo(id);
        assertThat(parsed.number()).isEqualTo(7);
        assertThat(parsed.tag()).isEqualTo(SHA);
        assertThat(parsed.status()).isEqualTo("failed");
        assertThat(parsed.initiator()).isEqualTo("Casey Test");
        assertThat(parsed.abandonedBy()).isEqualTo("Robin Test");
        assertThat(parsed.failure()).isEqualTo("pull_failed");
        assertThat(parsed.failedDeployer()).isEqualTo("worker-a");
        assertThat(parsed.failureMessage()).isEqualTo("the pull failed");
        assertThat(parsed.createdAt()).isEqualTo(Instant.parse("2026-12-04T10:00:00Z"));
        assertThat(parsed.finishedAt()).isEqualTo(Instant.parse("2026-12-04T10:05:00Z"));
        assertThat(parsed.lastActivityAt()).isEqualTo(Instant.parse("2026-12-04T10:05:00Z"));
    }

    @Test
    void aRunningDeploymentHasNoEndAndNoOutcome() {
        ObjectNode node = valid(UUID.randomUUID()).put("status", "running");
        node.putNull("finished_at");

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.finishedAt()).isNull();
        assertThat(parsed.failure()).isNull();
        assertThat(parsed.abandonedBy()).isNull();
    }

    @Test
    void noTimeIsLaterThanTheTimeOfThisLogos() {
        // An entry from the future would stay at the top of the log, and a watermark from the future would hide what follows.
        ObjectNode node = valid(UUID.randomUUID())
            .put("created_at", "2027-01-01T00:00:00Z")
            .put("finished_at", "2028-01-01T00:00:00Z")
            .put("last_activity_at", "2029-01-01T00:00:00Z");

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.createdAt()).isEqualTo(NOW);
        assertThat(parsed.finishedAt()).isEqualTo(NOW);
        assertThat(parsed.lastActivityAt()).isEqualTo(NOW);
    }

    @Test
    void aDeploymentDoesNotEndBeforeItStarted() {
        ObjectNode node = valid(UUID.randomUUID()).put("finished_at", "2026-12-04T09:00:00Z");

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.finishedAt()).isEqualTo(parsed.createdAt());
    }

    @Test
    void textIsCleanedAndCutToWhatTheTableKeeps() {
        ObjectNode node = valid(UUID.randomUUID())
            .put("tag", "  tag\u0000with\ncontrol\u001b  ")
            .put("initiator", "Casey\tTest")
            .put("failure_message", "m".repeat(400))
            .put("failed_deployer", "d".repeat(150));

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.tag()).isEqualTo("tag with control");
        assertThat(parsed.initiator()).isEqualTo("Casey Test");
        assertThat(parsed.failureMessage()).hasSize(300);
        assertThat(parsed.failedDeployer()).hasSize(100);
    }

    @Test
    void aCutNeverSplitsACharacterThatHasTwoUnits() {
        ObjectNode node = valid(UUID.randomUUID()).put("tag", "😀".repeat(200));

        String tag = PeerDeployment.parse(node, NOW).orElseThrow().tag();

        assertThat(tag.codePointCount(0, tag.length())).isEqualTo(128);
        assertThat(Character.isHighSurrogate(tag.charAt(tag.length() - 1))).isFalse();
    }

    @Test
    void anInitiatorWithoutANameIsUnknownAndAFailureOfNoKnownShapeIsLeftOut() {
        ObjectNode node = valid(UUID.randomUUID()).put("initiator", "   ").put("failure", "Not A Code!");

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.initiator()).isEqualTo("unknown");
        assertThat(parsed.failure()).isNull();
    }

    @Test
    void aValueOfTheWrongTypeCountsAsMissing() {
        ObjectNode node = valid(UUID.randomUUID()).put("initiator", 5).put("failed_deployer", true);

        PeerDeployment parsed = PeerDeployment.parse(node, NOW).orElseThrow();

        assertThat(parsed.initiator()).isEqualTo("unknown");
        assertThat(parsed.failedDeployer()).isNull();
    }

    @Test
    void anEntryThatIsNotADeploymentIsLeftOut() {
        ObjectNode noId = valid(UUID.randomUUID());
        noId.remove("id");
        ObjectNode badId = valid(UUID.randomUUID()).put("id", "not-a-uuid");
        ObjectNode textNumber = valid(UUID.randomUUID()).put("number", "7");
        ObjectNode fractionNumber = valid(UUID.randomUUID()).put("number", 7.5);
        ObjectNode negativeNumber = valid(UUID.randomUUID()).put("number", -1);
        ObjectNode hugeNumber = valid(UUID.randomUUID());
        hugeNumber.set("number", JSON.getNodeFactory().numberNode(new java.math.BigInteger("99999999999999999999")));
        ObjectNode noTag = valid(UUID.randomUUID());
        noTag.remove("tag");
        ObjectNode blankTag = valid(UUID.randomUUID()).put("tag", "  ");
        ObjectNode unknownStatus = valid(UUID.randomUUID()).put("status", "exploded");
        ObjectNode badCreated = valid(UUID.randomUUID()).put("created_at", "yesterday");
        ObjectNode noActivity = valid(UUID.randomUUID());
        noActivity.remove("last_activity_at");

        for (JsonNode node : new JsonNode[] {noId, badId, textNumber, fractionNumber, negativeNumber, hugeNumber, noTag,
            blankTag, unknownStatus, badCreated, noActivity, JSON.getNodeFactory().textNode("x"),
            JSON.getNodeFactory().arrayNode(), JSON.getNodeFactory().nullNode(), null}) {
            assertThat(PeerDeployment.parse(node, NOW)).as("%s", node).isEmpty();
        }
    }

    private static ObjectNode valid(UUID id) {
        return JSON.createObjectNode()
            .put("id", id.toString())
            .put("number", 7)
            .put("tag", SHA)
            .put("status", "failed")
            .put("initiator", "Casey Test")
            .put("created_at", "2026-12-04T10:00:00Z")
            .put("finished_at", "2026-12-04T10:05:00Z")
            .put("last_activity_at", "2026-12-04T10:05:00Z");
    }
}
