package de.tum.cit.aet.logos.logoswebservice.deployments;

import java.time.Duration;

import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.boot.context.properties.bind.DefaultValue;

/**
 * Settings for deployments from Logos. A Logos deploys only itself: its deployers obey it, and no setting chooses
 * where it deploys. A Logos without deployers has nothing to deploy, and its page says so.
 *
 * @param protect              whether this Logos is protected: it lists only builds of main, its page asks the admin to
 *                             confirm in a dialog, it accepts only the tags of {@code restrictedTagPattern}, and it
 *                             refuses a build that lacks a database change of the running version. Default: yes, so
 *                             that a Logos that nobody configured is safe. Prod keeps it; Dev and Test switch it off.
 * @param agentWorkerRequired require an enrolled agent-worker deployer before starting a plan
 * @param restrictedTagPattern which tags a protected Logos accepts. Default: full commit hashes, which only builds of
 *                             main have, and release versions such as {@code 1.0.2}
 * @param silenceLimit         how long a started step may stay silent before Logos ends it as timed out
 * @param onlineAfter          a deployer counts as online if it was seen within this time
 * @param pollHoldMax          the longest time a request for orders waits for one to appear
 * @param githubToken          a GitHub token for the list of builds and the database check, or empty. GitHub allows 60
 *                             requests per hour without a token and 5,000 with one. The token needs no permissions.
 * @param environment          the host name of this Logos, taken from LOGOS_DOMAIN. Each deployment records it, so
 *                             that the Audit Log says where a deployment ran. It is a label and changes nothing else.
 *                             Empty: no label.
 */
@ConfigurationProperties(prefix = "logos.deployments")
public record DeploymentProperties(
    @DefaultValue("true") boolean protect,
    String restrictedTagPattern,
    Duration silenceLimit,
    Duration onlineAfter,
    Duration pollHoldMax,
    String githubToken,
    @DefaultValue("false") boolean agentWorkerRequired,
    String environment
) {

    /**
     * Full commit hashes and release versions. A build of main is tagged with its commit hash; a build of a pull
     * request is tagged {@code pr-<number>-<hash>} and does not match. The release workflow tags the image of the
     * release {@code v1.0.2} with {@code 1.0.2}, without the {@code v} of the git tag. A suffix such as {@code -rc1} is
     * allowed.
     */
    public static final String DEFAULT_RESTRICTED_TAG_PATTERN =
        "([0-9a-f]{40}|[0-9]+\\.[0-9]+\\.[0-9]+(-[A-Za-z0-9.-]+)?)";

    public DeploymentProperties {
        restrictedTagPattern = restrictedTagPattern == null || restrictedTagPattern.isBlank()
            ? DEFAULT_RESTRICTED_TAG_PATTERN : restrictedTagPattern.strip();
        silenceLimit = silenceLimit == null ? Duration.ofMinutes(30) : silenceLimit;
        onlineAfter = onlineAfter == null ? Duration.ofSeconds(90) : onlineAfter;
        pollHoldMax = pollHoldMax == null ? Duration.ofSeconds(30) : pollHoldMax;
        githubToken = githubToken == null ? "" : githubToken.strip();
        environment = environment == null ? "" : environment.strip();
    }

    @Override
    public String toString() {
        // The token must not reach a log.
        return "DeploymentProperties[protect=" + protect + ", restrictedTagPattern=" + restrictedTagPattern
            + ", silenceLimit=" + silenceLimit + ", onlineAfter=" + onlineAfter + ", pollHoldMax=" + pollHoldMax
            + ", githubToken=" + (githubToken.isEmpty() ? "none" : "set") + ", environment=" + environment + "]";
    }
}
