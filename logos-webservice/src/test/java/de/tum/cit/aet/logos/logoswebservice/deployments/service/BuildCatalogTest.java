package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import java.time.Instant;
import java.util.List;

import org.junit.jupiter.api.Test;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.BuildsDTO;

class BuildCatalogTest {

    private static final String OLD = "1".repeat(40);
    private static final String NEW = "2".repeat(40);
    private static final String CANCELLED = "3".repeat(40);

    private final GitHubBuildSource source = mock(GitHubBuildSource.class);

    private BuildCatalog catalog(boolean protect) {
        return new BuildCatalog(source, new DeploymentProperties(protect, null, null, null, null, null, false, null));
    }

    private static GitHubBuildSource.Run run(String sha, String committed, String started, Integer... pullRequests) {
        return new GitHubBuildSource.Run(sha, "commit " + sha.charAt(0), Instant.parse(committed),
            Instant.parse(started), List.of(pullRequests));
    }

    private static List<String> tags(BuildsDTO list) {
        return list.builds().stream().map(BuildsDTO.BuildDTO::tag).toList();
    }

    @Test
    void aProtectedLogosListsThePublishedBuildsOfMainOnly() {
        when(source.mainRuns()).thenReturn(List.of(
            run(CANCELLED, "2026-11-28T10:00:00Z", "2026-11-28T10:00:00Z"),
            run(OLD, "2026-11-27T10:00:00Z", "2026-11-27T10:00:00Z"),
            run(NEW, "2026-11-28T09:00:00Z", "2026-11-28T09:00:00Z")));
        when(source.imageExists(anyString())).thenReturn(true);
        when(source.imageExists(CANCELLED)).thenReturn(false);

        BuildsDTO list = catalog(true).list(false);

        // The newest commit first, and no build without an image.
        assertThat(tags(list)).containsExactly(NEW, OLD);
        assertThat(list.error()).isNull();
        verify(source, never()).pullRequestRuns();
    }

    @Test
    void anUnprotectedLogosAddsTheBuildsOfOpenPullRequests() {
        when(source.mainRuns()).thenReturn(List.of(run(OLD, "2026-11-27T10:00:00Z", "2026-11-27T10:00:00Z")));
        when(source.pullRequestRuns()).thenReturn(List.of(
            run(NEW, "2026-11-28T09:00:00Z", "2026-11-28T09:00:00Z", 263),
            run(CANCELLED, "2026-11-28T08:00:00Z", "2026-11-28T08:00:00Z")));
        when(source.imageExists(anyString())).thenReturn(true);

        BuildsDTO list = catalog(false).list(false);

        // A run without an open pull request has no tag.
        assertThat(tags(list)).containsExactly("pr-263-" + NEW, OLD);
        assertThat(list.builds().getFirst().pullRequest()).isEqualTo(263);
    }

    @Test
    void theRunsAreReadAgainOnlyWhenAskedFor() {
        when(source.mainRuns()).thenReturn(List.of());
        BuildCatalog catalog = catalog(true);

        catalog.list(false);
        catalog.list(false);
        verify(source, times(1)).mainRuns();
        catalog.list(true);
        verify(source, times(2)).mainRuns();
    }

    @Test
    void aProblemKeepsTheLastListAndSaysWhy() {
        when(source.mainRuns())
            .thenReturn(List.of(run(OLD, "2026-11-27T10:00:00Z", "2026-11-27T10:00:00Z")))
            .thenThrow(new BuildSourceException("GitHub could not be reached."));
        when(source.imageExists(OLD)).thenReturn(true);
        BuildCatalog catalog = catalog(true);
        catalog.list(false);

        BuildsDTO list = catalog.list(true);

        assertThat(tags(list)).containsExactly(OLD);
        assertThat(list.error()).isEqualTo("GitHub could not be reached.");
    }

    @Test
    void theNewestBuildOfAPullRequestIsTheLastRunThatPublished() {
        when(source.mainRuns()).thenReturn(List.of());
        // The run of the cancelled commit started last but published nothing.
        when(source.pullRequestRuns()).thenReturn(List.of(
            run(OLD, "2026-11-28T11:00:00Z", "2026-11-28T08:00:00Z", 263),
            run(NEW, "2026-11-28T07:00:00Z", "2026-11-28T09:00:00Z", 263),
            run(CANCELLED, "2026-11-28T10:00:00Z", "2026-11-28T10:00:00Z", 263)));
        when(source.imageExists(anyString())).thenReturn(true);
        when(source.imageExists("pr-263-" + CANCELLED)).thenReturn(false);

        assertThat(catalog(false).newest(263)).map(BuildCatalog.Build::tag).contains("pr-263-" + NEW);
        assertThat(catalog(false).newest(null)).isEmpty();
    }
}
