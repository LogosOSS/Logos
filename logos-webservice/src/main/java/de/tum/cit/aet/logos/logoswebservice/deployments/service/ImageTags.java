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
        Matcher commit = COMMIT.matcher(tag);
        if (commit.matches()) {
            return Optional.of(commit.group(2));
        }
        return RELEASE.matcher(tag).matches() ? Optional.of("v" + tag) : Optional.empty();
    }

    /** The number of the pull request, for a tag of the form {@code pr-<number>}. */
    public static OptionalInt movingPullRequest(String tag) {
        Matcher matcher = MOVING_PULL_REQUEST.matcher(tag);
        return matcher.matches() ? OptionalInt.of(Integer.parseInt(matcher.group(1))) : OptionalInt.empty();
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
