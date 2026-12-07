package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.UUID;
import java.util.stream.Collectors;

import org.springframework.dao.DataIntegrityViolationException;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.support.TransactionTemplate;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.common.ConflictException;
import de.tum.cit.aet.logos.logoswebservice.common.ForbiddenException;
import de.tum.cit.aet.logos.logoswebservice.common.NotFoundException;
import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.OverviewDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.PlanDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.dto.TagCheckDTO;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.Deployer;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeployerKind;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentPlan;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentStep;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.PlanStatus;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.StepStatus;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeploymentPlanRepository;
import de.tum.cit.aet.logos.logoswebservice.deployments.repository.DeploymentStepRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.User;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.UserRepository;

/**
 * What a person who may deploy does with deployments (see {@link DeploymentAccess}): look at the deployers and the
 * history, start a plan, abandon a plan. A Logos deploys only itself.
 *
 * <p>A plan is the core first, then all workers (see {@link PlanSequencer}). Only one plan may run: a second start is
 * refused, and a plan that is stuck ends by the silence limit, or when its starter or a Logos admin abandons it.
 */
@Service
public class DeploymentService {

    private static final int MAX_LIST = 50;

    private final DeploymentProperties properties;
    private final DeploymentChecks checks;
    private final DeploymentPlanRepository plans;
    private final DeploymentStepRepository steps;
    private final DeployerService deployers;
    private final UserRepository users;
    private final DeploymentViews views;
    private final DeploymentAccess access;
    private final TransactionTemplate transactions;
    private Clock clock = Clock.systemUTC();

    public DeploymentService(
            DeploymentProperties properties,
            DeploymentChecks checks,
            DeploymentPlanRepository plans,
            DeploymentStepRepository steps,
            DeployerService deployers,
            UserRepository users,
            DeploymentViews views,
            DeploymentAccess access,
            TransactionTemplate transactions) {
        this.properties = properties;
        this.checks = checks;
        this.plans = plans;
        this.steps = steps;
        this.deployers = deployers;
        this.users = users;
        this.views = views;
        this.access = access;
        this.transactions = transactions;
    }

    void setClock(Clock clock) {
        this.clock = clock;
    }

    // ------------------------------------------------------------------ Looking

    @Transactional(readOnly = true)
    public OverviewDTO overview() {
        Instant now = clock.instant();
        List<Deployer> all = deployers.list();
        String blocked = blockedReason(all, plans.findFirstByStatus(PlanStatus.running).isPresent(), now);
        return new OverviewDTO(
            properties.protect(),
            all.stream().map(deployer -> views.deployer(deployer, now)).toList(),
            blocked == null,
            blocked);
    }

    /** The latest plans. Each says whether this user may abandon it now. */
    @Transactional(readOnly = true)
    public List<PlanDTO> plans(int limit, AuthContext auth) {
        List<DeploymentPlan> found = plans.findTop50ByOrderByCreatedAtDesc();
        List<DeploymentPlan> limited = found.subList(0, Math.min(found.size(), Math.max(1, Math.min(limit, MAX_LIST))));
        Map<UUID, List<DeploymentStep>> stepsByPlan = steps
            .findByPlanIdIn(limited.stream().map(DeploymentPlan::getId).toList())
            .stream()
            .collect(Collectors.groupingBy(DeploymentStep::getPlanId));
        return limited.stream()
            .map(plan -> views.brief(plan, stepsByPlan.getOrDefault(plan.getId(), List.of()), canAbandon(auth, plan)))
            .toList();
    }

    @Transactional(readOnly = true)
    public PlanDTO plan(UUID id, AuthContext auth) {
        DeploymentPlan plan = plans.findById(id).orElseThrow(() -> new NotFoundException("There is no such deployment."));
        return views.detail(plan, steps.findByPlanIdOrderByPositionAscDeployerNameAsc(id), canAbandon(auth, plan));
    }

    // ------------------------------------------------------------------ Starting and abandoning

    /**
     * Start a deployment of a tag, after the checks of {@link DeploymentChecks}. They ask GitHub, so they run before
     * the transaction. On an unprotected Logos the plan can have another tag than the one asked for: the exact tag of a
     * moving one.
     *
     * <p>A core deployer has to exist and to be online: the core goes first, and an order that nobody takes would only
     * wait. A worker makes its own row when its node manager asks for orders, so workers can be there before the core
     * deployer is. An offline worker does not block the start; its step ends by the silence limit.
     */
    public PlanDTO start(String requested, AuthContext auth) {
        TagCheckDTO check = checks.check(requested);
        if (check.refusal() != null) {
            throw new ConflictException(check.refusal());
        }
        return transactions.execute(status -> create(check.tag(), auth));
    }

    private PlanDTO create(String tag, AuthContext auth) {
        Instant now = clock.instant();
        List<Deployer> all = deployers.list();
        Optional<DeploymentPlan> running = plans.findFirstByStatus(PlanStatus.running);
        String blocked = blockedReason(all, running.isPresent(), now);
        if (blocked != null) {
            throw new ConflictException(blocked);
        }

        DeploymentPlan plan = new DeploymentPlan();
        plan.setId(UUID.randomUUID());
        plan.setNumber(plans.nextNumber());
        plan.setTag(tag);
        plan.setStatus(PlanStatus.running);
        plan.setInitiator(initiatorName(auth));
        plan.setInitiatorUserId(auth == null ? null : auth.userId());
        plan.setEnvironment(properties.environment().isEmpty() ? null : properties.environment());
        plan.setCreatedAt(now);
        plan.setLastActivityAt(now);

        List<DeploymentStep> planSteps = new ArrayList<>();
        int position = 0;
        for (Deployer deployer : all) {
            DeploymentStep step = new DeploymentStep();
            step.setId(UUID.randomUUID());
            step.setPlanId(plan.getId());
            step.setPosition(deployer.getKind() == DeployerKind.core ? 0 : ++position);
            step.setKind(deployer.getKind());
            step.setDeployerId(deployer.getId());
            step.setDeployerName(deployer.getName());
            step.setStatus(deployer.getKind() == DeployerKind.core ? StepStatus.ordered : StepStatus.waiting);
            step.setLastActivityAt(now);
            planSteps.add(step);
        }
        try {
            plans.saveAndFlush(plan);
        } catch (DataIntegrityViolationException e) {
            // Another copy of the webservice started a plan at the same moment.
            throw new ConflictException("A deployment is running.");
        }
        steps.saveAll(planSteps);
        return views.detail(plan, planSteps, canAbandon(auth, plan));
    }

    /**
     * Close a plan that its starter or a Logos admin wants to end. Steps that did not start never will. A step that
     * runs on a host goes on there, and so does one whose order a deployer fetched already: Logos cannot take an order
     * back.
     */
    @Transactional
    public PlanDTO abandon(UUID id, AuthContext auth) {
        DeploymentPlan plan = plans.findByIdForUpdate(id).orElseThrow(() -> new NotFoundException("There is no such deployment."));
        if (!access.mayAbandon(auth, plan)) {
            throw new ForbiddenException("Only the person who started this deployment or a Logos admin can abandon it.");
        }
        if (plan.getStatus() != PlanStatus.running) {
            throw new ConflictException("The deployment has ended already.");
        }
        List<DeploymentStep> planSteps = steps.findByPlanIdOrderByPositionAscDeployerNameAsc(id);
        PlanSequencer.abandon(plan, planSteps, initiatorName(auth), clock.instant());
        steps.saveAll(planSteps);
        plans.save(plan);
        return views.detail(plan, planSteps, false);
    }

    // ------------------------------------------------------------------ Helpers

    /** Whether the page offers this user to abandon the plan: it runs, and {@link DeploymentAccess} allows it. */
    private boolean canAbandon(AuthContext auth, DeploymentPlan plan) {
        return plan.getStatus() == PlanStatus.running && access.mayAbandon(auth, plan);
    }

    private String blockedReason(List<Deployer> all, boolean running, Instant now) {
        if (running) {
            return "A deployment is running.";
        }
        if (all.isEmpty()) {
            return "No deployer is set up yet.";
        }
        if (all.stream().noneMatch(deployer -> deployer.getKind() == DeployerKind.core)) {
            return "No core deployer is set up yet. The core deployer goes first.";
        }
        if (all.stream().noneMatch(deployer -> deployer.getKind() == DeployerKind.agent_worker)
                && (properties.agentWorkerRequired() || deployers.hasRegisteredAgentWorker())) {
            return "The dedicated agent worker requires an agent-worker deployer. Add it on the Deployments page.";
        }
        for (Deployer deployer : all) {
            if (deployer.getKind() != DeployerKind.worker && !deployers.isOnline(deployer, now)) {
                String role = deployer.getKind() == DeployerKind.core ? "core" : "agent-worker";
                return deployer.getLastSeenAt() == null
                    ? "The " + role + " deployer " + deployer.getName() + " has not connected yet."
                    : "The " + role + " deployer " + deployer.getName() + " was last seen "
                        + minutesSince(deployer.getLastSeenAt(), now) + " min ago.";
            }
        }
        return null;
    }

    private static long minutesSince(Instant then, Instant now) {
        return Math.max(1, Duration.between(then, now).toMinutes());
    }

    /** The name of the person for the history. A user without a name shows the user name. */
    private String initiatorName(AuthContext auth) {
        if (auth == null || auth.userId() == null) {
            return "unknown";
        }
        return users.findById(auth.userId())
            .map(DeploymentService::displayName)
            .orElse("user " + auth.userId());
    }

    private static String displayName(User user) {
        String full = ((user.getPrename() == null ? "" : user.getPrename()) + " "
            + (user.getName() == null ? "" : user.getName())).strip();
        return full.isEmpty() ? user.getUsername() : full;
    }
}
