package de.tum.cit.aet.logos.logoswebservice.deployments.dto;

/** The bodies of the requests of the Deployments page. */
public final class DeploymentRequests {

    private DeploymentRequests() {
    }

    public record StartPlan(String tag) {}

    /** {@code kind} is optional. Defaults to {@code core}. GPU workers register with their provider key. */
    public record CreateDeployer(String name, String kind) {}
}
