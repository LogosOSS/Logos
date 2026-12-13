package de.tum.cit.aet.logos.logoswebservice.deployments.entity;

/** What a deployer replaces: the core of Logos, a GPU worker, or the dedicated agent worker. The core goes first in a plan. */
public enum DeployerKind {
    core, worker, agent_worker
}
