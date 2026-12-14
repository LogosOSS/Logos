package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import org.junit.jupiter.api.Test;

import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;

class NodeDeploymentNoticeTest {
    private final ObjectNode report = new ObjectMapper().createObjectNode()
        .put("node", "node-a").put("tag", "v2").put("outcome", "succeeded");
    private final NodeDeploymentNotice notice = new NodeDeploymentNotice(report);

    @Test
    void successSummarizesTheDrainAndRunWithoutRepeatingTheImage() {
        report.put("message", "Running v2");
        assertThat(notice.type()).isEqualTo(NotificationType.deployment);
        assertThat(notice.title()).isEqualTo("node-a now runs v2");
        assertThat(notice.body()).isNull();
        report.put("drain_seconds", 42).put("drained_requests", 3).put("requested_by", "https://example.org/runs/42");
        report.putArray("sole_replica_models").add("m1").add("m2");
        assertThat(notice.body()).isEqualTo("3 requests were running; drained in 42 s.\n2 models had no other node · run 42");
        report.put("drained_requests", 1);
        report.putArray("sole_replica_models").add("m1");
        assertThat(notice.body()).startsWith("1 request was running; drained in 42 s.\n1 model had no other node");
        report.put("drained_requests", 0);
        assertThat(notice.body()).startsWith("No requests were running; drained in 42 s.");
    }

    @Test
    void unchangedIsStillASuccessAndRequestersFitOneLine() {
        report.put("outcome", "unchanged").put("requested_by", "x".repeat(200) + "\nextra");
        assertThat(notice.title()).isEqualTo("node-a already runs v2");
        assertThat(notice.type()).isEqualTo(NotificationType.deployment);
        assertThat(notice.body()).isEqualTo("x".repeat(60));
    }

    @Test
    void failedRollbacksCallForActionAndDetailsStayOutOfThePreview() {
        report.put("outcome", "failed").put("message", "Pull failed. Check logs.");
        assertThat(notice.title()).isEqualTo("Deploying v2 on node-a failed");
        assertThat(notice.type()).isEqualTo(NotificationType.deployment_failed);
        assertThat(notice.body()).isEqualTo("Pull failed.");
        report.put("failure", "rollback_failed").put("message", "x".repeat(500));
        assertThat(notice.title()).contains("needs manual action");
        assertThat(notice.body()).hasSize(100).endsWith("…");
        report.put("node", "n".repeat(400));
        assertThat(notice.title()).hasSize(255);
    }
}
