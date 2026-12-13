package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.util.Map;
import java.util.regex.Pattern;

import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;

/**
 * Which image tags this Logos may be given. Every tag must be a Docker tag, because the deployer passes it to Compose.
 * A protected Logos (Prod) accepts only builds of main, tagged with their commit hash, and release versions such as
 * {@code 1.0.2}, which come from reviewed code and name what runs. A pull request build can run on Dev and Test, which
 * are not protected.
 */
@Component
public class TagPolicy {

    /** The grammar of a Docker tag, and the same limit the deployers check before they use a tag. */
    private static final Pattern DOCKER_TAG = Pattern.compile("[A-Za-z0-9_][A-Za-z0-9._-]{0,127}");
    /** The tags that the node managers keep for images of their own, with what each one is for. */
    private static final Map<String, String> RESERVED =
        Map.of("previous", "the previous version", "prefetched", "an image downloaded early");

    private final DeploymentProperties properties;
    private final Pattern restricted;

    public TagPolicy(DeploymentProperties properties) {
        this.properties = properties;
        this.restricted = Pattern.compile(properties.restrictedTagPattern());
    }

    /** @throws IllegalArgumentException with a message for the admin if the tag is not allowed */
    public void check(String tag) {
        if (tag == null || !DOCKER_TAG.matcher(tag).matches()) {
            throw new IllegalArgumentException("The tag is not a Docker image tag.");
        }
        if (RESERVED.containsKey(tag)) {
            throw new IllegalArgumentException(
                "The tag '" + tag + "' is reserved for " + RESERVED.get(tag) + " on the hosts.");
        }
        if (properties.protect() && !restricted.matcher(tag).matches()) {
            throw new IllegalArgumentException(
                "This Logos accepts only builds of main (the full commit hash) and release versions like '1.0.2', not '"
                    + tag + "'.");
        }
    }
}
