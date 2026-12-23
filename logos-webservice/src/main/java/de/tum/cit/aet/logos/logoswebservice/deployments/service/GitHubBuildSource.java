package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.io.IOException;
import java.net.http.HttpClient;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.List;
import java.util.Optional;
import java.util.Set;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatusCode;
import org.springframework.http.client.JdkClientHttpRequestFactory;
import org.springframework.stereotype.Component;
import org.springframework.web.client.HttpClientErrorException;
import org.springframework.web.client.RestClient;
import org.springframework.web.client.RestClientException;
import org.springframework.web.client.RestClientResponseException;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;

/**
 * What GitHub and the container registry know about the published builds of Logos: the successful runs of the build
 * workflow, whether the registry has the image of a tag, a file of a commit, and how two commits relate. All of it is
 * public data; the optional token only raises the request limit of GitHub. Every method throws
 * {@link BuildSourceException} if it gets no answer.
 */
@Component
public class GitHubBuildSource {

    static final String REPOSITORY = "LogosOSS/Logos";
    static final String GITHUB_API = "https://api.github.com/repos/" + REPOSITORY;
    static final String BUILD_RUNS = "/actions/workflows/logos_build-and-push-docker.yml/runs?status=success";
    static final String REGISTRY = "https://ghcr.io";
    /** The image that stands for a build: the core needs it first, and a successful run published all images. */
    static final String IMAGE = "logososs/logos-webservice";
    private static final String MANIFEST_TYPES = String.join(", ",
        "application/vnd.oci.image.index.v1+json",
        "application/vnd.docker.distribution.manifest.list.v2+json",
        "application/vnd.oci.image.manifest.v1+json",
        "application/vnd.docker.distribution.manifest.v2+json");
    /** The registry gives anonymous tokens that last five minutes. */
    private static final Duration REGISTRY_TOKEN_TTL = Duration.ofMinutes(4);
    private static final Logger log = LoggerFactory.getLogger(GitHubBuildSource.class);

    /**
     * A successful run of the build workflow in the repository itself.
     *
     * @param sha          the commit that was built
     * @param title        the first line of the message of that commit
     * @param committedAt  when the commit was made
     * @param startedAt    when the run was created
     * @param pullRequests the open pull requests of the run; empty for a build of main
     */
    public record Run(String sha, String title, Instant committedAt, Instant startedAt, List<Integer> pullRequests) {}

    private final RestClient http;
    private final ObjectMapper json;
    private final String githubToken;
    private Clock clock = Clock.systemUTC();
    private String registryToken;
    private Instant registryTokenUntil = Instant.EPOCH;

    @Autowired
    public GitHubBuildSource(DeploymentProperties properties, ObjectMapper json) {
        this(defaultClient(), json, properties.githubToken());
    }

    GitHubBuildSource(RestClient http, ObjectMapper json, String githubToken) {
        this.http = http;
        this.json = json;
        this.githubToken = githubToken;
    }

    private static RestClient defaultClient() {
        JdkClientHttpRequestFactory factory = new JdkClientHttpRequestFactory(
            HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(3)).build());
        factory.setReadTimeout(Duration.ofSeconds(10));
        return RestClient.builder().requestFactory(factory).build();
    }

    void setClock(Clock clock) {
        this.clock = clock;
    }

    // ------------------------------------------------------------------ GitHub

    /** The latest successful builds of main, newest first. */
    public List<Run> mainRuns() {
        return runs(BUILD_RUNS + "&event=push&branch=main&per_page=40", Set.of("push"));
    }

    /** The latest successful builds of pull requests, newest first. */
    public List<Run> pullRequestRuns() {
        // Older images of open pull requests were published on pull_request. Read both events in one request.
        return runs(BUILD_RUNS + "&per_page=100", Set.of("pull_request_target", "pull_request"));
    }

    /** A file as it is in a commit or a git tag, or empty if GitHub knows no such file there. */
    public Optional<String> file(String ref, String path) {
        return github("application/vnd.github.raw+json", "/contents/" + path + "?ref={ref}", ref);
    }

    /**
     * How {@code head} relates to {@code base}: {@code ahead}, {@code behind}, {@code identical} or {@code diverged}.
     * Empty if GitHub does not know one of them.
     */
    public Optional<String> compare(String base, String head) {
        return github("application/vnd.github+json", "/compare/{base}...{head}?per_page=1", base, head)
            .map(body -> read(body).path("status").asText(""))
            .filter(status -> !status.isEmpty());
    }

    private List<Run> runs(String path, Set<String> events) {
        String body = github("application/vnd.github+json", path)
            .orElseThrow(() -> new BuildSourceException("GitHub knows no build workflow of " + REPOSITORY + "."));
        List<Run> found = new ArrayList<>();
        for (JsonNode run : read(body).path("workflow_runs")) {
            // A run of a fork publishes nothing, and neither does a run of Dependabot.
            if (!events.contains(run.path("event").asText())
                    || !REPOSITORY.equalsIgnoreCase(run.path("head_repository").path("full_name").asText())
                    || "dependabot[bot]".equals(run.path("actor").path("login").asText())) {
                continue;
            }
            String sha = run.path("head_sha").asText("");
            Instant startedAt = instant(run.path("created_at").asText(""));
            if (sha.isEmpty() || startedAt == null) {
                continue;
            }
            build(run, sha, startedAt).ifPresent(found::add);
        }
        return found;
    }

    private static Optional<Run> build(JsonNode run, String sha, Instant startedAt) {
        List<Integer> pullRequests = new ArrayList<>();
        for (JsonNode pullRequest : run.path("pull_requests")) {
            if (pullRequest.path("number").canConvertToInt()) {
                pullRequests.add(pullRequest.path("number").asInt());
            }
        }
        String displayTitle = run.path("display_title").asText(sha);
        if ("pull_request_target".equals(run.path("event").asText())) {
            // The workflow names the run after the exact image it built. The associated PR can have moved on,
            // and the workflow's base commit is not the source of a PR image.
            Integer number = ImageTags.build(displayTitle).pullRequest();
            if (number == null || !pullRequests.contains(number)) {
                return Optional.empty();
            }
            pullRequests = List.of(number);
            String built = ImageTags.commitHash(displayTitle).orElseThrow();
            if (!built.equals(sha)) {
                return Optional.of(new Run(built, "Pull request #" + number, startedAt, startedAt, pullRequests));
            }
        }
        String message = run.path("head_commit").path("message").asText("").strip();
        String title = message.isEmpty() ? displayTitle : message.lines().findFirst().orElse(sha).strip();
        Instant committedAt = instant(run.path("head_commit").path("timestamp").asText(""));
        return Optional.of(new Run(sha, title, committedAt == null ? startedAt : committedAt, startedAt, pullRequests));
    }

    /** The answer of GitHub, or empty for "not found". */
    private Optional<String> github(String accept, String path, Object... variables) {
        try {
            return Optional.ofNullable(http.get()
                .uri(GITHUB_API + path, variables)
                .headers(headers -> {
                    headers.set(HttpHeaders.ACCEPT, accept);
                    headers.set("X-GitHub-Api-Version", "2022-11-28");
                    if (!githubToken.isEmpty()) {
                        headers.setBearerAuth(githubToken);
                    }
                })
                .retrieve()
                .body(String.class));
        } catch (HttpClientErrorException.NotFound e) {
            return Optional.empty();
        } catch (RestClientResponseException e) {
            log.warn("GitHub answered a request about the builds with HTTP {}", e.getStatusCode().value());
            throw new BuildSourceException(refusal(e.getStatusCode(), e.getResponseHeaders()), e);
        } catch (RestClientException e) {
            log.warn("GitHub could not be reached: {}", e.getMessage());
            throw new BuildSourceException("GitHub could not be reached.", e);
        }
    }

    private static String refusal(HttpStatusCode status, HttpHeaders headers) {
        boolean forbiddenForNow = status.value() == 403 && headers != null
            && ("0".equals(headers.getFirst("x-ratelimit-remaining"))
                || headers.getFirst(HttpHeaders.RETRY_AFTER) != null);
        boolean limited = status.value() == 429 || forbiddenForNow;
        if (limited) {
            return "The request limit of GitHub is used up. Try again later, or set LOGOS_DEPLOYMENTS_GITHUB_TOKEN.";
        }
        if (status.value() == 401) {
            return "GitHub refused the token in LOGOS_DEPLOYMENTS_GITHUB_TOKEN.";
        }
        return "GitHub answered with HTTP " + status.value() + ".";
    }

    // ------------------------------------------------------------------ Registry

    /** Whether the registry has the image of a tag. */
    public boolean imageExists(String tag) {
        String token = registryToken();
        try {
            http.head()
                .uri(REGISTRY + "/v2/" + IMAGE + "/manifests/{tag}", tag)
                .header(HttpHeaders.AUTHORIZATION, "Bearer " + token)
                .header(HttpHeaders.ACCEPT, MANIFEST_TYPES)
                .retrieve()
                .toBodilessEntity();
            return true;
        } catch (HttpClientErrorException.NotFound e) {
            return false;
        } catch (RestClientException e) {
            log.warn("The container registry could not be asked about a tag: {}", e.getMessage());
            throw new BuildSourceException("The container registry could not be reached.", e);
        }
    }

    private synchronized String registryToken() {
        if (registryToken != null && clock.instant().isBefore(registryTokenUntil)) {
            return registryToken;
        }
        String body;
        try {
            body = http.get()
                .uri(REGISTRY + "/token?service=ghcr.io&scope=repository:" + IMAGE + ":pull")
                .retrieve()
                .body(String.class);
        } catch (RestClientException e) {
            log.warn("The container registry gave no token: {}", e.getMessage());
            throw new BuildSourceException("The container registry could not be reached.", e);
        }
        String token = body == null ? "" : read(body).path("token").asText("");
        if (token.isEmpty()) {
            throw new BuildSourceException("The container registry gave no token.");
        }
        registryToken = token;
        registryTokenUntil = clock.instant().plus(REGISTRY_TOKEN_TTL);
        return token;
    }

    // ------------------------------------------------------------------ Helpers

    private JsonNode read(String body) {
        try {
            return json.readTree(body);
        } catch (IOException e) {
            throw new BuildSourceException("The answer about the builds could not be read.", e);
        }
    }

    private static Instant instant(String text) {
        try {
            return OffsetDateTime.parse(text).toInstant();
        } catch (DateTimeParseException e) {
            return null;
        }
    }
}
