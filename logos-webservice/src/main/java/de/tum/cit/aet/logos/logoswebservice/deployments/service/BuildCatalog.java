package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Optional;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;

import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.BuildsDTO;

/**
 * The builds that this Logos can deploy: builds of main, and on an unprotected Logos also builds of open pull requests.
 * A build is offered when its run of the build workflow succeeded and the registry has its image, so a run that was
 * cancelled or published nothing does not show up. The runs are read at most once a minute unless the admin asks for a
 * new list.
 */
@Component
public class BuildCatalog {

    /** The most builds that the list holds. */
    static final int MAX_LISTED = 40;
    private static final Duration RUNS_TTL = Duration.ofSeconds(60);
    /** How long the registry is not asked again about a tag. An image that was there can go when its PR closes. */
    private static final Duration FOUND_TTL = Duration.ofMinutes(10);
    private static final Duration MISSING_TTL = Duration.ofSeconds(60);

    /**
     * A build as the runs of the workflow tell it.
     *
     * @param pullRequest the number of the pull request, or null for a build of main
     */
    public record Build(String tag, String sha, String title, Instant committedAt, Instant startedAt,
                        Integer pullRequest) {}

    private record Presence(boolean found, Instant checkedAt) {}

    private final GitHubBuildSource source;
    private final DeploymentProperties properties;
    private final Map<String, Presence> presence = new ConcurrentHashMap<>();
    private Clock clock = Clock.systemUTC();
    private List<Build> runs;
    private Instant runsReadAt = Instant.EPOCH;
    /** The last list that could be made, for when GitHub or the registry do not answer. */
    private volatile List<Build> lastListed = List.of();

    public BuildCatalog(GitHubBuildSource source, DeploymentProperties properties) {
        this.source = source;
        this.properties = properties;
    }

    void setClock(Clock clock) {
        this.clock = clock;
    }

    /** The builds for the page. {@code refresh} reads the runs again instead of using the last ones. */
    public BuildsDTO list(boolean refresh) {
        try {
            List<Build> newest = runs(refresh).stream()
                .sorted(Comparator.comparing(Build::committedAt).reversed())
                .limit(MAX_LISTED)
                .toList();
            lastListed = published(newest);
            return dto(lastListed, null);
        } catch (BuildSourceException e) {
            return dto(lastListed, e.getMessage());
        }
    }

    /**
     * The newest finished build of the pull request, or of main if {@code pullRequest} is null. "Newest" is the run
     * that started last. Always reads the runs again, so a build that just finished counts.
     */
    public Optional<Build> newest(Integer pullRequest) {
        return runs(true).stream()
            .filter(build -> Objects.equals(build.pullRequest(), pullRequest))
            .sorted(Comparator.comparing(Build::startedAt).reversed())
            .filter(build -> isPublished(build.tag()))
            .findFirst();
    }

    private synchronized List<Build> runs(boolean refresh) {
        if (!refresh && runs != null && clock.instant().isBefore(runsReadAt.plus(RUNS_TTL))) {
            return runs;
        }
        Map<String, Build> byTag = new LinkedHashMap<>();
        for (GitHubBuildSource.Run run : source.mainRuns()) {
            add(byTag, run, null);
        }
        if (!properties.protect()) {
            for (GitHubBuildSource.Run run : source.pullRequestRuns()) {
                run.pullRequests().forEach(pullRequest -> add(byTag, run, pullRequest));
            }
        }
        runs = List.copyOf(byTag.values());
        runsReadAt = clock.instant();
        return runs;
    }

    /** The runs come newest first, so the first run of a commit stays. */
    private static void add(Map<String, Build> byTag, GitHubBuildSource.Run run, Integer pullRequest) {
        String tag = ImageTags.commitTag(run.sha(), pullRequest);
        byTag.putIfAbsent(tag,
            new Build(tag, run.sha(), run.title(), run.committedAt(), run.startedAt(), pullRequest));
    }

    /** Those of the builds whose image the registry has, in the same order. The registry is asked in parallel. */
    private List<Build> published(List<Build> builds) {
        try (ExecutorService executor = Executors.newVirtualThreadPerTaskExecutor()) {
            List<Future<Boolean>> checks = builds.stream()
                .map(build -> executor.submit(() -> isPublished(build.tag())))
                .toList();
            List<Build> found = new ArrayList<>();
            for (int i = 0; i < builds.size(); i++) {
                if (checks.get(i).get()) {
                    found.add(builds.get(i));
                }
            }
            return found;
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new BuildSourceException("The list of builds was interrupted.", e);
        } catch (ExecutionException e) {
            if (e.getCause() instanceof BuildSourceException failure) {
                throw failure;
            }
            throw new IllegalStateException("A check of the registry failed", e.getCause());
        }
    }

    private boolean isPublished(String tag) {
        Instant now = clock.instant();
        Presence known = presence.get(tag);
        if (known != null && now.isBefore(known.checkedAt().plus(known.found() ? FOUND_TTL : MISSING_TTL))) {
            return known.found();
        }
        boolean found = source.imageExists(tag);
        if (presence.size() > 1000) {
            presence.clear();
        }
        presence.put(tag, new Presence(found, now));
        return found;
    }

    private static BuildsDTO dto(List<Build> builds, String error) {
        return new BuildsDTO(
            builds.stream()
                .map(build -> new BuildsDTO.BuildDTO(
                    build.tag(), build.sha(), build.title(), build.committedAt(), build.pullRequest()))
                .toList(),
            error);
    }
}
