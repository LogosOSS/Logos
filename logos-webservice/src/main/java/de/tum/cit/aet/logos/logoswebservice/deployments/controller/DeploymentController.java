package de.tum.cit.aet.logos.logoswebservice.deployments.controller;

import java.util.List;
import java.util.UUID;

import org.springframework.http.HttpStatus;
import org.springframework.http.ResponseEntity;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.DeleteMapping;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestAttribute;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.BuildsDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.DeployerDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.DeploymentRequests;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.OverviewDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.PlanDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.TagCheckDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.BuildCatalog;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeployerService;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeploymentAccess;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeploymentChecks;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeploymentService;
import de.tum.cit.aet.logos.logoswebservice.deployments.service.DeploymentViews;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;

/**
 * The deployments page: the overview, the builds to deploy, the history, starting and abandoning a deployment, and the
 * deployers. A Logos admin may use all of it. On a Logos without protection, app admins and app developers may use the
 * page too, but not the deployers and their keys (see {@link DeploymentAccess}). An endpoint without a rule of its own
 * is for Logos admins only.
 */
@RestController
@RequestMapping("/deployments")
@PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
public class DeploymentController {

    /** The parts of the page that {@link DeploymentAccess} opens to more people than the Logos admins. */
    private static final String MAY_DEPLOY = "@deploymentAccess.mayDeploy(authentication)";

    private final DeploymentService deployments;
    private final DeployerService deployers;
    private final DeploymentViews views;
    private final BuildCatalog builds;
    private final DeploymentChecks checks;

    public DeploymentController(
            DeploymentService deployments,
            DeployerService deployers,
            DeploymentViews views,
            BuildCatalog builds,
            DeploymentChecks checks) {
        this.deployments = deployments;
        this.deployers = deployers;
        this.views = views;
        this.builds = builds;
        this.checks = checks;
    }

    @GetMapping("/overview")
    @PreAuthorize(MAY_DEPLOY)
    public OverviewDTO overview() {
        return deployments.overview();
    }

    /** The published builds that can be deployed. {@code refresh} reads them again instead of using the last list. */
    @GetMapping("/builds")
    @PreAuthorize(MAY_DEPLOY)
    public BuildsDTO builds(@RequestParam(defaultValue = "false") boolean refresh) {
        return builds.list(refresh);
    }

    /** What a deployment of a tag would do, without starting one: the page asks before the user confirms. */
    @GetMapping("/check")
    @PreAuthorize(MAY_DEPLOY)
    public TagCheckDTO check(@RequestParam String tag) {
        return checks.check(tag);
    }

    @GetMapping("/plans")
    @PreAuthorize(MAY_DEPLOY)
    public List<PlanDTO> plans(
            @RequestParam(defaultValue = "50") int limit,
            @RequestAttribute("authContext") AuthContext auth) {
        return deployments.plans(limit, auth);
    }

    @GetMapping("/plans/{id}")
    @PreAuthorize(MAY_DEPLOY)
    public PlanDTO plan(@PathVariable UUID id, @RequestAttribute("authContext") AuthContext auth) {
        return deployments.plan(id, auth);
    }

    @PostMapping("/plans")
    @PreAuthorize(MAY_DEPLOY)
    public ResponseEntity<PlanDTO> start(
            @RequestBody DeploymentRequests.StartPlan body,
            @RequestAttribute("authContext") AuthContext auth) {
        PlanDTO plan = deployments.start(body.tag(), auth);
        return ResponseEntity.status(HttpStatus.CREATED).body(plan);
    }

    /** Only the person who started the plan, or a Logos admin, may abandon it. The service checks that. */
    @PostMapping("/plans/{id}/abandon")
    @PreAuthorize(MAY_DEPLOY)
    public PlanDTO abandon(@PathVariable UUID id, @RequestAttribute("authContext") AuthContext auth) {
        return deployments.abandon(id, auth);
    }

    @GetMapping("/deployers")
    public List<DeployerDTO> deployers() {
        var now = java.time.Instant.now();
        return deployers.list().stream().map(deployer -> views.deployer(deployer, now)).toList();
    }

    /**
     * Enroll a core or agent-worker deployer. The key in the answer is shown once and cannot be read again. A worker is not made here: it
     * uses the worker key of its provider and shows up when its node manager asks for orders for the first time.
     */
    @PostMapping("/deployers")
    public ResponseEntity<DeployerDTO.Created> createDeployer(
            @RequestBody DeploymentRequests.CreateDeployer body,
            @RequestAttribute("authContext") AuthContext auth) {
        DeployerService.Created created = deployers.create(body.name(), body.kind(), auth.userId());
        return ResponseEntity.status(HttpStatus.CREATED).body(created(created));
    }

    /** Give a core or agent-worker deployer a new key. The old key stops working at once. A worker has no deployer key. */
    @PostMapping("/deployers/{id}/key")
    public DeployerDTO.Created replaceKey(@PathVariable UUID id) {
        return created(deployers.replaceKey(id));
    }

    @DeleteMapping("/deployers/{id}")
    public ResponseEntity<Void> deleteDeployer(@PathVariable UUID id) {
        deployers.delete(id);
        return ResponseEntity.noContent().build();
    }

    private DeployerDTO.Created created(DeployerService.Created created) {
        return new DeployerDTO.Created(views.deployer(created.deployer(), java.time.Instant.now()), created.key());
    }
}
