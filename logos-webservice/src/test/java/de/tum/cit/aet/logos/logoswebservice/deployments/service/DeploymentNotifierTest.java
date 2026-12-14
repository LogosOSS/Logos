package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import static org.assertj.core.api.Assertions.assertThat;

import java.util.UUID;

import org.junit.jupiter.api.Test;

import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentPlan;

class DeploymentNotifierTest {

    private static final String SHA = "b15c83c4bfde4bc9188e32afdb1b706e56f526e0";

    private static DeploymentPlan plan(String tag, String reason) {
        DeploymentPlan plan = new DeploymentPlan();
        plan.setId(UUID.randomUUID());
        plan.setNumber(12);
        plan.setTag(tag);
        plan.setReason(reason);
        return plan;
    }

    @Test
    void aCommitHashBecomesANewVersionAndTheOtherTagsStayReadable() {
        assertThat(DeploymentNotifier.version(SHA)).isEqualTo("a new version");
        assertThat(DeploymentNotifier.version("pr-263-" + SHA)).isEqualTo("PR 263");
        assertThat(DeploymentNotifier.version("1.0.2")).isEqualTo("1.0.2");
        assertThat(DeploymentNotifier.version("latest")).isEqualTo("latest");
        assertThat(DeploymentNotifier.version("pr-263")).isEqualTo("pr-263");
    }

    @Test
    void aSuccessSaysWhatRunsAndHowManyDeployersWereUpdated() {
        assertThat(DeploymentNotifier.body(plan(SHA, null), true, 4, 4)).isEqualTo("Now runs a new version · 4/4 deployers updated");
    }

    @Test
    void aFailureSaysHowFarItGotAndWhy() {
        String body = DeploymentNotifier.body(plan(SHA, "dev-core: docker compose up failed\nsecond line"), false, 0, 4);

        assertThat(body).isEqualTo("0/4 deployers updated · dev-core: docker compose up failed");
    }

    @Test
    void aLongReasonIsCutAndTheCountsStay() {
        String body = DeploymentNotifier.body(plan(SHA, "dev-core: " + "x".repeat(300)), false, 3, 4);

        assertThat(body).startsWith("3/4 deployers updated · ").hasSize(100).endsWith("…");
    }

    @Test
    void theTitleNamesTheDeploymentAndItsOutcome() {
        assertThat(DeploymentNotifier.title(plan(SHA, null), "succeeded")).isEqualTo("Deployment #12 succeeded");
        assertThat(DeploymentNotifier.title(plan(SHA, null), "rolled_back")).isEqualTo("Deployment #12 rolled back");
    }
}
