package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.UUID;
import java.util.stream.Collectors;

import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.TagCheckDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeployerKind;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentPlan;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentStep;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeploymentPlanRepository;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeploymentStepRepository;

/**
 * What happens to a tag before a deployment starts.
 *
 * <ol>
 * <li>The tag rules of this Logos apply ({@link TagPolicy}).</li>
 * <li>On an unprotected Logos, a moving tag ({@code latest} or {@code pr-<number>}) becomes the tag of the newest
 * finished build, so that the deployment records the commit that runs. Without such a build it stays as it is.</li>
 * <li>The build is compared with the database ({@link DatabaseChangeCheck}). A protected Logos refuses a build that
 * lacks a change; the others warn.</li>
 * <li>A protected Logos also warns about a build that is older than the one deployed last.</li>
 * </ol>
 *
 * <p>A part that cannot be checked, for example because GitHub does not answer, becomes a warning and refuses nothing,
 * so a problem at GitHub does not stop deployments.
 */
@Component
public class DeploymentChecks {

    private static final int NAMED_FILES = 3;

    private final DeploymentProperties properties;
    private final TagPolicy tagPolicy;
    private final BuildCatalog builds;
    private final DatabaseChangeCheck databaseChanges;
    private final GitHubBuildSource source;
    private final DeploymentPlanRepository plans;
    private final DeploymentStepRepository steps;

    public DeploymentChecks(
            DeploymentProperties properties,
            TagPolicy tagPolicy,
            BuildCatalog builds,
            DatabaseChangeCheck databaseChanges,
            GitHubBuildSource source,
            DeploymentPlanRepository plans,
            DeploymentStepRepository steps) {
        this.properties = properties;
        this.tagPolicy = tagPolicy;
        this.builds = builds;
        this.databaseChanges = databaseChanges;
        this.source = source;
        this.plans = plans;
        this.steps = steps;
    }

    /** @throws IllegalArgumentException with a message for the admin if the tag rules do not allow the tag */
    public TagCheckDTO check(String requested) {
        tagPolicy.check(requested);
        List<String> warnings = new ArrayList<>();
        String tag = properties.protect() ? requested : exactTag(requested, warnings);
        String refusal = null;
        Optional<String> ref = ImageTags.gitRef(tag);
        if (ref.isEmpty()) {
            if (warnings.isEmpty()) {
                warnings.add("Logos cannot compare this tag with the database, because it names no commit.");
            }
        } else {
            try {
                List<String> missing = databaseChanges.missingIn(ref.get());
                if (missing.isEmpty()) {
                    if (properties.protect()) {
                        olderThanLast(ref.get()).ifPresent(warnings::add);
                    }
                } else if (properties.protect()) {
                    refusal = "This Logos refuses the build, because it lacks database changes of the version that "
                        + "runs now (" + names(missing) + "). To undo a release, revert its code, keep its database "
                        + "change, and deploy the new build.";
                } else {
                    warnings.add("This build lacks database changes of the version that runs now (" + names(missing)
                        + "). It may not start or work.");
                }
            } catch (BuildSourceException e) {
                warnings.add("Logos could not compare this build with the database. " + e.getMessage());
            }
        }
        return new TagCheckDTO(tag, refusal, warnings);
    }

    private String exactTag(String requested, List<String> warnings) {
        if (ImageTags.LATEST.equals(requested)) {
            return newestBuild(null, requested, "main", warnings);
        }
        var pullRequest = ImageTags.movingPullRequest(requested);
        if (pullRequest.isPresent()) {
            int number = pullRequest.getAsInt();
            return newestBuild(number, requested, "pull request " + number, warnings);
        }
        return requested;
    }

    private String newestBuild(Integer pullRequest, String requested, String of, List<String> warnings) {
        String kept = " The deployment uses " + requested + " and does not record which commit runs.";
        try {
            Optional<BuildCatalog.Build> newest = builds.newest(pullRequest);
            if (newest.isPresent()) {
                return newest.get().tag();
            }
            warnings.add("There is no finished build of " + of + " with a commit tag." + kept);
        } catch (BuildSourceException e) {
            warnings.add("The newest build of " + of + " could not be found. " + e.getMessage() + kept);
        }
        return requested;
    }

    /** A warning if the commit of {@code ref} came before the one of the last deployment. Silent if that is unknown. */
    private Optional<String> olderThanLast(String ref) {
        Optional<String> last = lastDeployedTag();
        Optional<String> lastRef = last.flatMap(ImageTags::gitRef);
        if (lastRef.isEmpty() || lastRef.get().equals(ref)) {
            return Optional.empty();
        }
        try {
            return source.compare(lastRef.get(), ref)
                .filter("behind"::equals)
                .map(status -> "This build is older than the one deployed last (" + ImageTags.shortForm(last.get())
                    + ").");
        } catch (BuildSourceException e) {
            return Optional.empty();
        }
    }

    /** The tag of the last deployment whose core succeeded: the version that the core runs, if Logos deployed it. */
    private Optional<String> lastDeployedTag() {
        List<DeploymentPlan> recent = plans.findTop30ByOrderByCreatedAtDesc();
        Map<UUID, List<DeploymentStep>> stepsByPlan = steps
            .findByPlanIdIn(recent.stream().map(DeploymentPlan::getId).toList())
            .stream()
            .collect(Collectors.groupingBy(DeploymentStep::getPlanId));
        return recent.stream()
            .filter(plan -> stepsByPlan.getOrDefault(plan.getId(), List.of()).stream()
                .anyMatch(step -> step.getKind() == DeployerKind.core && step.getStatus().isOk()))
            .map(DeploymentPlan::getTag)
            .findFirst();
    }

    private static String names(List<String> files) {
        String named = String.join(", ", files.subList(0, Math.min(NAMED_FILES, files.size())));
        return files.size() > NAMED_FILES ? named + " and " + (files.size() - NAMED_FILES) + " more" : named;
    }
}
