package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.hamcrest.Matchers.containsString;
import static org.springframework.test.web.client.ExpectedCount.once;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.header;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.headerDoesNotExist;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.method;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.requestTo;
import static org.springframework.test.web.client.response.MockRestResponseCreators.withResourceNotFound;
import static org.springframework.test.web.client.response.MockRestResponseCreators.withStatus;
import static org.springframework.test.web.client.response.MockRestResponseCreators.withSuccess;

import java.time.Instant;
import java.util.List;

import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpMethod;
import org.springframework.http.HttpStatus;
import org.springframework.http.MediaType;
import org.springframework.test.web.client.MockRestServiceServer;
import org.springframework.web.client.RestClient;

import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;

class GitHubBuildSourceTest {

    private static final String MAIN_RUNS = "https://api.github.com/repos/LogosOSS/Logos/actions/workflows/"
        + "logos_build-and-push-docker.yml/runs?status=success&event=push&branch=main&per_page=40";
    private static final String RECENT_RUNS = "https://api.github.com/repos/LogosOSS/Logos/actions/workflows/"
        + "logos_build-and-push-docker.yml/runs?status=success&per_page=100";
    private static final String TOKEN = "https://ghcr.io/token?service=ghcr.io"
        + "&scope=repository:logososs/logos-webservice:pull";
    private static final String MANIFEST = "https://ghcr.io/v2/logososs/logos-webservice/manifests/";

    private final RestClient.Builder builder = RestClient.builder();
    private final MockRestServiceServer server = MockRestServiceServer.bindTo(builder).build();

    private GitHubBuildSource source(String token) {
        return new GitHubBuildSource(builder.build(), new ObjectMapper(), token);
    }

    private static String run(String sha, String message, String repository, String actor) {
        return """
            {"event": "push", "head_sha": "%s", "display_title": "shown title", "created_at": "2026-11-28T08:00:05Z",
             "head_commit": {"message": "%s", "timestamp": "2026-11-28T09:00:00+01:00"},
             "head_repository": {"full_name": "%s"}, "actor": {"login": "%s"}, "pull_requests": [{"number": 7}]}
            """.formatted(sha, message, repository, actor);
    }

    @Test
    void aTargetBuildResolvesToThePublishedTagEvenAfterThePullRequestAdvances() {
        String built = "b".repeat(40);
        String tag = "pr-7-" + built;
        String body = """
            {"workflow_runs": [
              {"event": "pull_request_target", "display_title": "%s", "head_sha": "%s",
               "head_commit": {"message": "Base commit"}, "created_at": "2026-11-28T08:00:05Z",
               "head_repository": {"full_name": "LogosOSS/Logos"},
               "pull_requests": [{"number": 7, "head": {"sha": "%s"}}]}]}
            """.formatted(tag, "a".repeat(40), "c".repeat(40));
        server.expect(requestTo(MAIN_RUNS)).andRespond(withSuccess("{\"workflow_runs\":[]}", MediaType.APPLICATION_JSON));
        server.expect(requestTo(RECENT_RUNS)).andRespond(withSuccess(body, MediaType.APPLICATION_JSON));
        server.expect(requestTo(TOKEN)).andRespond(withSuccess("{\"token\":\"anonymous\"}", MediaType.APPLICATION_JSON));
        server.expect(requestTo(MANIFEST + tag)).andExpect(method(HttpMethod.HEAD)).andRespond(withSuccess());

        BuildCatalog catalog = new BuildCatalog(source(""),
            new DeploymentProperties(false, null, null, null, null, null, false));
        BuildCatalog.Build build = catalog.newest(7).orElseThrow();

        assertThat(build.tag()).isEqualTo(tag);
        assertThat(build.sha()).isEqualTo(built);
        assertThat(build.title()).isEqualTo("Pull request #7");
        server.verify();
    }

    @Test
    void pullRequestBuildsKeepExistingTagsAndExcludeOtherEventsAndUnrelatedPullRequests() {
        String sha = "a".repeat(40);
        String body = """
            {"workflow_runs": [
              {"event": "pull_request", "head_sha": "%1$s", "created_at": "2026-11-28T08:00:05Z",
               "head_repository": {"full_name": "LogosOSS/Logos"}, "pull_requests": [{"number": 7}]},
              {"event": "pull_request_target", "head_sha": "%1$s", "display_title": "pr-8-%1$s",
               "created_at": "2026-11-28T08:00:05Z", "head_repository": {"full_name": "LogosOSS/Logos"},
               "pull_requests": [{"number": 7}]},
              {"event": "pull_request_target", "head_sha": "%1$s", "display_title": "pr-7-%1$s",
               "created_at": "2026-11-28T08:00:05Z", "head_repository": {"full_name": "LogosOSS/Logos"},
               "pull_requests": []},
              %2$s]}
            """.formatted(sha, run(sha, "Main commit", "LogosOSS/Logos", "developer"));
        server.expect(requestTo(RECENT_RUNS)).andRespond(withSuccess(body, MediaType.APPLICATION_JSON));

        assertThat(source("").pullRequestRuns()).singleElement().satisfies(run -> {
            assertThat(run.sha()).isEqualTo(sha);
            assertThat(run.pullRequests()).containsExactly(7);
        });
        server.verify();
    }

    @Test
    void aRunOfTheRepositoryIsReadWithItsCommit() {
        String body = "{\"workflow_runs\": [" + String.join(",",
            run("a".repeat(40), "Fix the caps (#1)\\n\\nDetails", "LogosOSS/Logos", "levente"),
            run("b".repeat(40), "From a fork", "someone/Logos", "someone"),
            run("c".repeat(40), "Bump a library", "LogosOSS/Logos", "dependabot[bot]")) + "]}";
        server.expect(requestTo(MAIN_RUNS))
            .andExpect(header("X-GitHub-Api-Version", "2022-11-28"))
            .andExpect(headerDoesNotExist(HttpHeaders.AUTHORIZATION))
            .andRespond(withSuccess(body, MediaType.APPLICATION_JSON));

        List<GitHubBuildSource.Run> runs = source("").mainRuns();

        assertThat(runs).containsExactly(new GitHubBuildSource.Run("a".repeat(40), "Fix the caps (#1)",
            Instant.parse("2026-11-28T08:00:00Z"), Instant.parse("2026-11-28T08:00:05Z"), List.of(7)));
        server.verify();
    }

    @Test
    void theTokenGoesToGitHubAndAUsedUpLimitIsExplained() {
        server.expect(requestTo(MAIN_RUNS))
            .andExpect(header(HttpHeaders.AUTHORIZATION, "Bearer ghp_test"))
            .andRespond(withStatus(HttpStatus.FORBIDDEN).header("x-ratelimit-remaining", "0"));

        assertThatThrownBy(() -> source("ghp_test").mainRuns())
            .isInstanceOf(BuildSourceException.class)
            .hasMessageContaining("request limit of GitHub is used up");
    }

    @Test
    void aFileOfAnUnknownCommitIsEmptyAndAComparisonIsRead() {
        server.expect(requestTo("https://api.github.com/repos/LogosOSS/Logos/contents/a/b.xml?ref=v1.0.2"))
            .andExpect(header(HttpHeaders.ACCEPT, "application/vnd.github.raw+json"))
            .andRespond(withResourceNotFound());
        server.expect(requestTo("https://api.github.com/repos/LogosOSS/Logos/compare/abc...def?per_page=1"))
            .andRespond(withSuccess("{\"status\": \"behind\"}", MediaType.APPLICATION_JSON));
        GitHubBuildSource source = source("");

        assertThat(source.file("v1.0.2", "a/b.xml")).isEmpty();
        assertThat(source.compare("abc", "def")).contains("behind");
        server.verify();
    }

    @Test
    void theRegistryIsAskedForTheManifestWithOneToken() {
        server.expect(once(), requestTo(TOKEN))
            .andRespond(withSuccess("{\"token\": \"anonymous\"}", MediaType.APPLICATION_JSON));
        server.expect(requestTo(MANIFEST + "abc"))
            .andExpect(method(HttpMethod.HEAD))
            .andExpect(header(HttpHeaders.AUTHORIZATION, "Bearer anonymous"))
            // Without the type of an image index the registry answers "not found" for a built image.
            .andExpect(header(HttpHeaders.ACCEPT, containsString("application/vnd.oci.image.index.v1+json")))
            .andRespond(withSuccess());
        server.expect(requestTo(MANIFEST + "missing"))
            .andExpect(method(HttpMethod.HEAD))
            .andRespond(withResourceNotFound());
        GitHubBuildSource source = source("");

        assertThat(source.imageExists("abc")).isTrue();
        assertThat(source.imageExists("missing")).isFalse();
        server.verify();
    }

    @Test
    void aRegistryErrorIsNotAMissingImage() {
        server.expect(requestTo(TOKEN))
            .andRespond(withSuccess("{\"token\": \"anonymous\"}", MediaType.APPLICATION_JSON));
        server.expect(requestTo(MANIFEST + "abc")).andRespond(withStatus(HttpStatus.SERVICE_UNAVAILABLE));

        assertThatThrownBy(() -> source("").imageExists("abc")).isInstanceOf(BuildSourceException.class);
    }
}
