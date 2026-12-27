package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.util.Optional;
import java.util.OptionalInt;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * The image tags that the build workflow publishes. A build of main is tagged with its full commit hash, a build of a
 * pull request with {@code pr-<number>-<hash>}, and a release with its version. {@code latest} and {@code pr-<number>}
 * move to each new build of main or of the pull request.
 */
public final class ImageTags {

    public static final String LATEST = "latest";

    /** What the tag of an image says about its build, as {@link #build(String)} reads it. */
    public static final String BUILD_MAIN = "main";
    public static final String BUILD_PULL_REQUEST = "pull_request";
    public static final String BUILD_RELEASE = "release";
    public static final String BUILD_MOVING = "moving";
    public static final String BUILD_OTHER = "other";

    private static final Pattern COMMIT = Pattern.compile("(pr-[0-9]+-)?([0-9a-f]{40})");
    private static final Pattern MOVING_PULL_REQUEST = Pattern.compile("pr-([0-9]{1,9})");
    private static final Pattern RELEASE = Pattern.compile("[0-9]+\\.[0-9]+\\.[0-9]+(-[A-Za-z0-9.-]+)?");
    private static final int SHORT_HASH = 7;

    private ImageTags() {
    }

    /** The tag of the build of a commit: of main, or of the pull request with this number. */
    public static String commitTag(String sha, Integer pullRequest) {
        return pullRequest == null ? sha : "pr-" + pullRequest + "-" + sha;
    }

    /** The commit hash or the git tag that the image of a tag was built from, if the tag names one. */
    public static Optional<String> gitRef(String tag) {
        Optional<String> commit = commitHash(tag);
        if (commit.isPresent()) {
            return commit;
        }
        return RELEASE.matcher(tag).matches() ? Optional.of("v" + tag) : Optional.empty();
    }

    /**
     * The full commit hash that a tag names: {@code <hash>} for a build of main and {@code pr-<number>-<hash>} for a
     * build of a pull request. A release or a moving tag names no commit.
     */
    public static Optional<String> commitHash(String tag) {
        Matcher commit = COMMIT.matcher(tag);
        return commit.matches() ? Optional.of(commit.group(2)) : Optional.empty();
    }

    /** The number of the pull request, for a tag of the form {@code pr-<number>}. */
    public static OptionalInt movingPullRequest(String tag) {
        Matcher matcher = MOVING_PULL_REQUEST.matcher(tag);
        return matcher.matches() ? OptionalInt.of(Integer.parseInt(matcher.group(1))) : OptionalInt.empty();
    }

    /**
     * Where an image comes from, by its tag: {@code kind} is {@link #BUILD_MAIN} for a commit hash,
     * {@link #BUILD_PULL_REQUEST} for {@code pr-<number>-<hash>}, {@link #BUILD_RELEASE} for a version,
     * {@link #BUILD_MOVING} for {@code latest} and {@code pr-<number>}, and {@link #BUILD_OTHER} for any other tag.
     * {@code pullRequest} is the number of the pull request of a pull request build, else null.
     */
    public record Build(String kind, Integer pullRequest) {
    }

    public static Build build(String tag) {
        Matcher commit = COMMIT.matcher(tag);
        if (commit.matches()) {
            String prefix = commit.group(1);
            return prefix == null ? new Build(BUILD_MAIN, null) : new Build(BUILD_PULL_REQUEST, pullRequestNumber(prefix));
        }
        if (RELEASE.matcher(tag).matches()) {
            return new Build(BUILD_RELEASE, null);
        }
        if (LATEST.equals(tag) || MOVING_PULL_REQUEST.matcher(tag).matches()) {
            return new Build(BUILD_MOVING, null);
        }
        return new Build(BUILD_OTHER, null);
    }

    /** The number in {@code pr-<number>-}, or null if it is too large for an int. */
    private static Integer pullRequestNumber(String prefix) {
        try {
            return Integer.parseInt(prefix.substring("pr-".length(), prefix.length() - 1));
        } catch (NumberFormatException e) {
            return null;
        }
    }

    /** The tag as a person reads it: a commit hash is cut to its first characters. */
    public static String shortForm(String tag) {
        Matcher commit = COMMIT.matcher(tag);
        if (!commit.matches()) {
            return tag;
        }
        String prefix = commit.group(1) == null ? "" : commit.group(1);
        return prefix + commit.group(2).substring(0, SHORT_HASH);
    }
}
