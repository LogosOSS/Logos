package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

import java.time.Instant;
import java.util.List;
import java.util.Optional;
import java.util.UUID;

import org.junit.jupiter.api.Test;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.TagCheckDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeployerKind;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentPlan;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentStep;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.StepStatus;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeploymentPlanRepository;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeploymentStepRepository;

class DeploymentChecksTest {

    private static final String SHA = "a".repeat(40);
    private static final String LAST = "b".repeat(40);

    private final BuildCatalog builds = mock(BuildCatalog.class);
    private final DatabaseChangeCheck database = mock(DatabaseChangeCheck.class);
    private final GitHubBuildSource source = mock(GitHubBuildSource.class);
    private final DeploymentPlanRepository plans = mock(DeploymentPlanRepository.class);
    private final DeploymentStepRepository steps = mock(DeploymentStepRepository.class);

    private DeploymentChecks checks(boolean protect) {
        DeploymentProperties properties = new DeploymentProperties(protect, null, null, null, null, null, false, null);
        return new DeploymentChecks(properties, new TagPolicy(properties), builds, database, source, plans, steps);
    }

    private static BuildCatalog.Build build(String tag) {
        return new BuildCatalog.Build(tag, SHA, "title", Instant.EPOCH, Instant.EPOCH, null);
    }

    private static DeploymentPlan plan(String tag) {
        DeploymentPlan plan = new DeploymentPlan();
        plan.setId(UUID.randomUUID());
        plan.setTag(tag);
        return plan;
    }

    private static DeploymentStep coreStep(DeploymentPlan plan, StepStatus status) {
        DeploymentStep step = new DeploymentStep();
        step.setPlanId(plan.getId());
        step.setKind(DeployerKind.core);
        step.setStatus(status);
        return step;
    }

    @Test
    void aMovingTagBecomesTheNewestBuildOnAnUnprotectedLogos() {
        when(builds.newest(null)).thenReturn(Optional.of(build(SHA)));
        when(builds.newest(263)).thenReturn(Optional.of(build("pr-263-" + SHA)));

        assertThat(checks(false).check("latest")).isEqualTo(new TagCheckDTO(SHA, null, List.of()));
        assertThat(checks(false).check("pr-263").tag()).isEqualTo("pr-263-" + SHA);
    }

    @Test
    void aMovingTagStaysWithAWarningIfNoBuildCanBeFound() {
        when(builds.newest(null)).thenThrow(new BuildSourceException("GitHub could not be reached."));

        TagCheckDTO check = checks(false).check("latest");

        assertThat(check.tag()).isEqualTo("latest");
        assertThat(check.refusal()).isNull();
        assertThat(check.warnings()).singleElement().asString()
            .contains("GitHub could not be reached.")
            .contains("does not record which commit runs");
    }

    @Test
    void onlyAProtectedLogosRefusesABuildThatLacksADatabaseChange() {
        when(database.missingIn(SHA)).thenReturn(List.of("1.xml", "2.xml", "3.xml", "4.xml"));
        when(database.missingIn("v1.0.2")).thenReturn(List.of("4.xml"));

        TagCheckDTO refused = checks(true).check(SHA);
        TagCheckDTO warned = checks(false).check("1.0.2");

        assertThat(refused.refusal())
            .startsWith("This Logos refuses the build")
            .contains("1.xml, 2.xml, 3.xml and 1 more");
        assertThat(refused.warnings()).isEmpty();
        assertThat(warned.refusal()).isNull();
        assertThat(warned.warnings()).singleElement().asString().contains("lacks database changes").contains("4.xml");
    }

    @Test
    void aDatabaseCheckThatCannotRunRefusesNothing() {
        when(database.missingIn(SHA)).thenThrow(new BuildSourceException("GitHub could not be reached."));

        TagCheckDTO check = checks(true).check(SHA);

        assertThat(check.refusal()).isNull();
        assertThat(check.warnings()).containsExactly(
            "Logos could not compare this build with the database. GitHub could not be reached.");
    }

    @Test
    void aProtectedLogosWarnsAboutABuildOlderThanTheOneThatRuns() {
        DeploymentPlan failed = plan("1.0.9");
        DeploymentPlan ran = plan(LAST);
        when(plans.findTop30ByOrderByCreatedAtDesc()).thenReturn(List.of(failed, ran));
        // The core of the newest deployment failed, so the one before it still runs.
        when(steps.findByPlanIdIn(any())).thenReturn(
            List.of(coreStep(failed, StepStatus.failed), coreStep(ran, StepStatus.succeeded)));
        when(source.compare(LAST, SHA)).thenReturn(Optional.of("behind"));

        assertThat(checks(true).check(SHA).warnings())
            .containsExactly("This build is older than the one deployed last (bbbbbbb).");
        assertThat(checks(false).check(SHA).warnings()).isEmpty();
    }
}
