package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.time.OffsetDateTime;
import java.util.Comparator;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.regex.Pattern;
import java.util.stream.Collectors;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.support.TransactionTemplate;

import de.tum.cit.aet.logos.logoswebservice.configuration.HfReachabilityUnavailableException;
import de.tum.cit.aet.logos.logoswebservice.configuration.ModelAlreadyAvailableException;
import de.tum.cit.aet.logos.logoswebservice.configuration.ModelNames;
import de.tum.cit.aet.logos.logoswebservice.configuration.ModelNotOnHuggingFaceException;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelLicenseResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelRequestsResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.RequestedModelResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamModelLicenseResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamModelRequestsResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamRequestedModelResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelLicenseApproval;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.RequestedModel;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.RequestedModelVote;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelAliasRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelLicenseApprovalRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.RequestedModelRepository;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.RequestedModelVoteRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Team;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.TeamMemberRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.TeamRepository;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationService;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfLicenseClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfLicenseClient.HfLicenseResult;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfReachabilityClient;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorHfReachabilityClient.HfReachabilityResult;

/**
 * The model-request voting feature: record demand for models Logos does not
 * serve yet, and show what everyone has asked for.
 *
 * This is a demand signal, not a configuration change — nothing here provisions
 * a model. Each user gets one vote per requested model; they can take the vote
 * back and cast it again. A name an admin later adds to {@code models} or to a
 * model's aliases is no longer "requested": voting for it is refused and it
 * drops out of the listing.
 *
 * Names are Hugging Face-style {@code provider/model} identifiers (e.g.
 * {@code openai/gpt-oss-120b}); a leading {@code https://huggingface.co/} URL
 * prefix is accepted and stripped, so a model is always stored under its
 * plain name.
 *
 * A submission is only recorded when the name passes the Hugging Face
 * precheck (via the orchestrator): the repository must be reachable for the
 * central HF_TOKEN, or gated — a gated repository can be pulled once an admin
 * accepts its license, so it is a legitimate request, flagged with
 * {@code is_gated = true}. The row carries the gating verdict in
 * {@code is_gated} (true when the Hub rejects the repository as gated, false
 * when it is reachable); a repository the Hub does not know at all is
 * refused. Rows that predate the precheck are backfilled by
 * {@link RequestedModelHfRechecker}, which also re-checks the flagged rows
 * hourly, so a license accepted in the meantime clears the flag without
 * anyone voting again.
 *
 * The first time a row gets the gating verdict, a Logos admin notification
 * ({@code gated_model_requested}) goes out with the vote — that is the
 * admins' cue that a license acceptance is pending.
 *
 * Every vote names the team the model is wanted for; the first team to ask is
 * recorded on the row ({@code first_requesting_team}) and never overwritten —
 * later votes from other teams count toward the total, they just do not
 * change who requested first. That team's app admin is the one who accepts
 * the license of a non-gated model (see the deployment-setting paragraph
 * below); gated models stay with the Logos admin.
 *
 * The license itself — the SPDX expression the model's Hugging Face card
 * declares plus the license file's text, and the acceptable-use policy file
 * the repository publishes alongside it (USE_POLICY.md, POLICY.md) — is
 * fetched from the Hub in the same pass through the orchestrator's central
 * HF_TOKEN and stored on the row: with the vote for a non-gated model, when
 * a gated row unflags (the token can read the repository for the first
 * time), and in the hourly recheck's backfill. A repository without a use
 * policy file stores nothing for it — that is not a state to flag, only
 * something to show or not show in the acceptance dialog.
 * Accepting the agreement — the Logos admin globally, a team's app admin per
 * team — is recorded in {@code model_license_approvals}; a gated row's global
 * acceptance is recorded automatically (without a user) the moment the row
 * unflags — by the recheck, or by a vote whose fresh precheck finds the
 * repository reachable — because accepting the repository's terms on Hugging
 * Face is what granted the central HF_TOKEN access in the first place.
 * Revoking the global acceptance removes the team acceptances that depend on
 * it.
 *
 * The deployment setting REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL (an environment
 * variable, true while unset) decides who accepts a non-gated model's
 * license. While it is true, the Logos admin accepts it globally first and
 * the requesting team's app admin accepts it per team after — the team's
 * listing reports the setting so the user interface can show the waiting
 * state until the global acceptance exists. While it is false, the team's
 * app admin is the only one who accepts it: the Logos admin's listing offers
 * the text read-only and recording the global acceptance is refused. Gated
 * models keep their handling either way: the Logos admin grants access on
 * Hugging Face, and the global acceptance is recorded when the repository
 * becomes readable.
 */
@Service
public class RequestedModelService {

    private static final Logger log = LoggerFactory.getLogger(RequestedModelService.class);

    /**
     * Arbitrary stable key identifying the requested-model name namespace to
     * {@code pg_advisory_xact_lock}; the value itself is meaningless.
     */
    private static final long REQUESTED_MODELS_NAMESPACE_LOCK_KEY = 0x5245514D4F444C53L; // "REQMODLS"

    /**
     * Maximum length of a requested-model name.
     *
     * The name column is {@code TEXT}, so nothing there rejects a long name —
     * but the registry's unique index {@code uq_requested_models_name_lower}
     * is a b-tree over {@code lower(name)}, and PostgreSQL refuses to store
     * index entries larger than 2704 bytes (half a default 8 kB page). An
     * unbounded name would therefore not fail a column check but blow up at
     * insert time with a raw database error. 255 characters stay far below
     * that even for multi-byte scripts, and are well past any real model name.
     */
    private static final int MAX_NAME_LENGTH = 255;

    /** Hugging Face URL prefix accepted in submitted names and stripped before processing. */
    private static final String HUGGINGFACE_URL_PREFIX = "https://huggingface.co/";

    /**
     * A requestable model name: {@code provider/model} in the Hugging Face
     * identifier form — alphanumerics, dots, dashes and underscores, with
     * exactly one slash between two non-empty parts.
     */
    private static final Pattern MODEL_NAME_PATTERN =
        Pattern.compile("[A-Za-z0-9._-]+/[A-Za-z0-9._-]+");

    /** License state: no fetch has run yet (pending retry by the recheck). */
    public static final String LICENSE_STATUS_PENDING = "pending";
    /** A license exists to accept (the file text, or the card-declared SPDX id). */
    public static final String LICENSE_STATUS_AVAILABLE = "available";
    /** The repository carries no license information at all. */
    public static final String LICENSE_STATUS_NO_LICENSE = "no_license";

    /** Lifecycle status of the model-request table's status column: gated. */
    public static final String STATUS_GATED = "gated";
    /** The agreement is not accepted yet (or the license is not fetched). */
    public static final String STATUS_PENDING = "pending";
    /** Accepted by the Logos admin and the requesting team's app admin. */
    public static final String STATUS_ACCEPTED = "accepted";
    /** Reserved: a calibration run for the model is in progress. */
    public static final String STATUS_CALIBRATION_RUNNING = "calibration_running";
    /** Reserved: the model's last calibration run did not succeed. */
    public static final String STATUS_CALIBRATION_FAILED = "calibration_failed";

    private final RequestedModelRepository requestedModelRepository;
    private final RequestedModelVoteRepository voteRepository;
    private final ModelRepository modelRepository;
    private final ModelAliasRepository modelAliasRepository;
    private final TeamMemberRepository teamMemberRepository;
    private final TeamRepository teamRepository;
    private final ModelLicenseApprovalRepository licenseApprovalRepository;
    private final OrchestratorHfReachabilityClient hfReachabilityClient;
    private final OrchestratorHfLicenseClient hfLicenseClient;
    private final NotificationService notificationService;
    private final TransactionTemplate transactionTemplate;
    /**
     * Whether the Logos admin's acceptance is part of the flow at all — the
     * REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL environment variable, true while
     * unset (see the class javadoc).
     */
    private final boolean requireAdminLicenseApproval;

    public RequestedModelService(RequestedModelRepository requestedModelRepository,
                                 RequestedModelVoteRepository voteRepository,
                                 ModelRepository modelRepository,
                                 ModelAliasRepository modelAliasRepository,
                                 TeamMemberRepository teamMemberRepository,
                                 TeamRepository teamRepository,
                                 ModelLicenseApprovalRepository licenseApprovalRepository,
                                 OrchestratorHfReachabilityClient hfReachabilityClient,
                                 OrchestratorHfLicenseClient hfLicenseClient,
                                 NotificationService notificationService,
                                 TransactionTemplate transactionTemplate,
                                 @Value("${REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL:true}")
                                 boolean requireAdminLicenseApproval) {
        this.requestedModelRepository = requestedModelRepository;
        this.voteRepository = voteRepository;
        this.modelRepository = modelRepository;
        this.modelAliasRepository = modelAliasRepository;
        this.teamMemberRepository = teamMemberRepository;
        this.teamRepository = teamRepository;
        this.licenseApprovalRepository = licenseApprovalRepository;
        this.hfReachabilityClient = hfReachabilityClient;
        this.hfLicenseClient = hfLicenseClient;
        this.notificationService = notificationService;
        this.transactionTemplate = transactionTemplate;
        this.requireAdminLicenseApproval = requireAdminLicenseApproval;
    }

    /**
     * Every requested model that is not yet served by Logos — neither by its
     * own name nor as an alias of a served model — most-voted first (ties
     * broken by name), alongside the deployment setting that decides whether
     * the Logos admin's acceptance is part of the flow (see the class
     * javadoc). Each entry carries its vote count and whether the given user
     * has voted for it, so the page can render the vote/undo control.
     */
    public ModelRequestsResponse list(Integer userId) {
        Set<String> available = modelRepository.findAll().stream()
            .map(model -> model.getName().toLowerCase(Locale.ROOT))
            .collect(java.util.stream.Collectors.toCollection(HashSet::new));
        modelAliasRepository.findAll().stream()
            .map(alias -> alias.getAlias().toLowerCase(Locale.ROOT))
            .forEach(available::add);

        Map<Integer, Long> voteCounts = new HashMap<>();
        Set<Integer> myVotedModelIds = new HashSet<>();
        for (RequestedModelVote vote : voteRepository.findAll()) {
            voteCounts.merge(vote.getRequestedModelId(), 1L, Long::sum);
            if (userId != null && userId.equals(vote.getUserId())) {
                myVotedModelIds.add(vote.getRequestedModelId());
            }
        }
        Set<Integer> licensedModelIds = licenseApprovalRepository.findAll().stream()
            .filter(approval -> approval.getTeamId() == null)
            .map(ModelLicenseApproval::getRequestedModelId)
            .collect(Collectors.toSet());
        // The teams that accepted each model, so the status column can tell an
        // accepted agreement (Logos admin and app admin) from a pending one.
        Map<Integer, Set<Integer>> teamApprovalsByModel = licenseApprovalRepository.findAll().stream()
            .filter(approval -> approval.getTeamId() != null)
            .collect(Collectors.groupingBy(ModelLicenseApproval::getRequestedModelId,
                Collectors.mapping(ModelLicenseApproval::getTeamId, Collectors.toSet())));

        List<RequestedModelResponse> models = requestedModelRepository.findAll().stream()
            .filter(model -> !available.contains(model.getName().toLowerCase(Locale.ROOT)))
            .map(model -> {
                boolean globalApproved = licensedModelIds.contains(model.getId());
                Integer firstTeam = model.getFirstRequestingTeam();
                boolean teamApproved = firstTeam != null
                    && teamApprovalsByModel.getOrDefault(model.getId(), Set.of()).contains(firstTeam);
                return new RequestedModelResponse(
                    model.getId(),
                    model.getName(),
                    voteCounts.getOrDefault(model.getId(), 0L).intValue(),
                    myVotedModelIds.contains(model.getId()),
                    model.getIsGated(),
                    firstTeam,
                    licenseStatusOf(model),
                    globalApproved,
                    statusOf(model, globalApproved, teamApproved));
            })
            .sorted(Comparator
                .comparingInt(RequestedModelResponse::requestCount).reversed()
                .thenComparing(RequestedModelResponse::name, String.CASE_INSENSITIVE_ORDER))
            .toList();
        return new ModelRequestsResponse(models, requireAdminLicenseApproval);
    }

    /**
     * Every model name Logos serves, regardless of the caller's team — the
     * same source the "already available" availability check reads — so the
     * request form's suggestions can point at a model that already exists even
     * when the caller's team cannot use it.
     */
    @Transactional(readOnly = true)
    public List<String> catalogModelNames() {
        return modelRepository.findAll().stream()
            .map(model -> model.getName())
            .sorted()
            .toList();
    }

    /**
     * Cast the user's vote for a model.
     *
     * The name must be a Hugging Face-style {@code provider/model} identifier
     * such as {@code openai/gpt-oss-120b}; a leading
     * {@code https://huggingface.co/} URL prefix is stripped before
     * processing, so the model is stored and listed under its plain name.
     *
     * Refused when the name is already served by Logos, as a model name or an
     * alias of one (it is not something to request); that check is repeated
     * under the shared model-name/alias namespace lock before persisting, so
     * a model or alias added while the precheck was in flight is refused, too.
     * Only then is the name
     * checked against Hugging Face through the orchestrator: the vote is
     * recorded when the repository is visible to the central HF_TOKEN or
     * gated (the row is then flagged with {@code is_gated = true}), refused
     * when the Hub does not know it, and retriable when the Hub could not be
     * asked. Otherwise the model's registry row is created if needed and the
     * user's vote recorded. For a non-gated model the license is fetched with
     * the vote (best effort — a failure leaves the row pending for the
     * recheck, it never fails the vote) and recorded on the row. The unique
     * (model, user) index means a second vote by the same user is a no-op —
     * everyone still gets exactly one vote.
     *
     * The vote names the team the model is wanted for: the caller must be a
     * member of it, and the first team to ask is recorded on the row (a row
     * that already carries one keeps it, so later teams only add votes).
     *
     * When this vote is the one that first flags the row gated, a Logos
     * admin notification ({@code gated_model_requested}) is published in the
     * same transaction: a rolled-back vote notifies no one, and later votes
     * for an already flagged model stay silent.
     *
     * @throws IllegalArgumentException when no name is given, the name is not
     *     in {@code provider/model} form, it exceeds the maximum length, no
     *     team is given, or the caller is not a member of the given team
     * @throws ModelAlreadyAvailableException when the name is already in Logos
     * @throws ModelNotOnHuggingFaceException when the Hub does not know the
     *     repository (or the central HF_TOKEN may not see it, for a reason
     *     other than gating)
     * @throws HfReachabilityUnavailableException when the precheck timed out
     *     or the orchestrator could not be reached
     */
    public RequestedModelResponse vote(Integer userId, String name, Integer teamId) {
        // Validation, the availability check and the Hugging Face precheck run
        // without a transaction: the precheck is a remote round trip (bounded
        // by the orchestrator's Hub timeout) and must not hold a pooled
        // database connection while it waits for the answer.
        if (name == null || name.isBlank()) {
            throw new IllegalArgumentException("A model name is required.");
        }
        requireUser(userId);
        ModelNames.rejectControlCharacters(name);
        String normalized = normalizeName(name);
        if (!MODEL_NAME_PATTERN.matcher(normalized).matches()) {
            throw new IllegalArgumentException(
                "The model name must be in provider/model form, e.g. 'openai/gpt-oss-120b'.");
        }
        if (normalized.length() > MAX_NAME_LENGTH) {
            throw new IllegalArgumentException(
                "The model name must be at most " + MAX_NAME_LENGTH + " characters.");
        }
        requireRequestingTeam(userId, teamId);
        if (isAlreadyAvailable(normalized)) {
            throw new ModelAlreadyAvailableException("This model is already available in Logos.");
        }
        boolean gated = requireModelOnHuggingFace(normalized);
        // A non-gated model's license is readable right now, so it is fetched
        // with the vote — outside the transaction, like the precheck, and
        // best effort: a failure leaves the row pending for the recheck and
        // never fails the vote.
        HfLicenseResult license = fetchLicenseBestEffort(gated, normalized);

        // Only the registry/vote persistence is transactional, so the advisory
        // locks are bound to the same transaction they protect.
        RequestedModelResponse response = transactionTemplate.execute(status -> {
            // The availability check above ran before the precheck, so a model
            // or alias may have been added since. Re-check under the shared
            // model-name/alias namespace lock — the same lock ModelService takes
            // for its mutations: a concurrent add either commits before we read
            // (and is rejected here) or waits for this transaction to finish.
            modelAliasRepository.lockModelAliasNamespace(
                ModelAliasRepository.MODEL_ALIAS_NAMESPACE_LOCK_KEY);
            if (isAlreadyAvailable(normalized)) {
                throw new ModelAlreadyAvailableException("This model is already available in Logos.");
            }
            requestedModelRepository.lockRequestedModelsNamespace(REQUESTED_MODELS_NAMESPACE_LOCK_KEY);
            final boolean[] created = { false };
            RequestedModel model = requestedModelRepository.findByNameIgnoreCase(normalized).orElseGet(() -> {
                created[0] = true;
                RequestedModel fresh = new RequestedModel();
                fresh.setName(normalized);
                return fresh;
            });
            // The precheck just answered: record its gating verdict with the
            // row.
            Boolean previousGated = model.getIsGated();
            model.setIsGated(gated);
            // The first team to request the model is recorded with the row —
            // also filling in rows that predate the column. A row that
            // already carries a team keeps it: later teams add votes, they
            // do not take the slot.
            if (model.getFirstRequestingTeam() == null) {
                model.setFirstRequestingTeam(teamId);
            }
            model = requestedModelRepository.save(model);
            if (license != null) {
                OffsetDateTime fetchedAt = OffsetDateTime.now();
                if (requestedModelRepository.storeLicenseAndUsePolicyIfAbsent(
                        model.getId(), license.licenseId(), license.licenseText(),
                        license.usePolicyFile(), license.usePolicyText(), fetchedAt) > 0) {
                    // The conditional update is a bulk statement that bypasses
                    // the managed entity — mirror it there, so the vote's
                    // response already reports the stored license state.
                    model.setLicenseId(license.licenseId());
                    model.setLicenseText(license.licenseText());
                    model.setUsePolicyFile(license.usePolicyFile());
                    model.setUsePolicyText(license.usePolicyText());
                    model.setLicenseFetchedDate(fetchedAt);
                    model.setUsePolicyFetchedDate(fetchedAt);
                }
            }

            if (Boolean.TRUE.equals(previousGated) && !gated) {
                // This vote's fresh precheck is what unflags the row: the
                // terms on Hugging Face were accepted, which granted the
                // central HF_TOKEN access — the license acceptance. Record
                // the global acceptance here, the way the recheck does for
                // its own unflag: the vote has just moved the row out of the
                // recheck's flagged set, so the recheck would never see this
                // transition.
                licenseApprovalRepository.recordGlobalApprovalIfAbsent(model.getId());
                // The admins' "go request access" task is done: close the
                // gated-model request notifications for this model for all of
                // them, not only the voter who just cleared the gate.
                notificationService.resolveGatedRequests(normalized);
                // The gate cleared through this vote, so the model is non-gated
                // now: its requesting team's app admins review the license.
                if (model.getFirstRequestingTeam() != null) {
                    publishTeamLicenseReview(normalized, model.getFirstRequestingTeam());
                }
            }

            if (gated && !Boolean.TRUE.equals(previousGated)) {
                // This vote is the one that flags the row gated: the Logos
                // admins accept the license, so they are the ones who need to
                // know. Published in this transaction, so a rolled-back vote
                // notifies no one; a row that was already flagged stays quiet.
                notificationService.publish(
                    NotificationType.gated_model_requested,
                    "Gated model requested",
                    "Gated model " + normalized + " has been requested.",
                    Map.of("model", normalized),
                    List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN)));
            }
            if (!gated && created[0]) {
                // A new non-gated request: its license is readable now. While the
                // deployment requires the Logos admin's acceptance they review it
                // first; otherwise the requesting team's app admins do directly.
                if (requireAdminLicenseApproval) {
                    notificationService.publish(
                        NotificationType.model_license_review,
                        "License review requested",
                        "Review and accept the license of " + normalized + ".",
                        Map.of("model", normalized),
                        List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN)));
                } else {
                    publishTeamLicenseReview(normalized, teamId);
                }
            }

            if (!voteRepository.existsByRequestedModelIdAndUserId(model.getId(), userId)) {
                RequestedModelVote vote = new RequestedModelVote();
                vote.setRequestedModelId(model.getId());
                vote.setUserId(userId);
                voteRepository.save(vote);
            }
            return toResponse(model, (int) voteRepository.countByRequestedModelId(model.getId()), true);
        });
        return response;
    }

    /**
     * Take the user's vote back for a model.
     *
     * Idempotent: undoing a vote that is not there (unknown model, or the user
     * did not vote) is a no-op. When a model's last vote is removed, its
     * registry row goes with it, so the list never shows a model nobody wants.
     *
     * The {@code https://huggingface.co/} prefix is stripped the same way as
     * in {@link #vote}, so a vote can be undone by URL or by plain name.
     *
     * @throws IllegalArgumentException when no name is given
     */
    @Transactional
    public RequestedModelResponse undo(Integer userId, String name) {
        if (name == null || name.isBlank()) {
            throw new IllegalArgumentException("A model name is required.");
        }
        requireUser(userId);
        String normalized = normalizeName(name);

        requestedModelRepository.lockRequestedModelsNamespace(REQUESTED_MODELS_NAMESPACE_LOCK_KEY);
        RequestedModel model = requestedModelRepository.findByNameIgnoreCase(normalized).orElse(null);
        if (model == null) {
            // No row: nothing was requested, so no license state either.
            return new RequestedModelResponse(
                null, normalized, 0, false, null, null, LICENSE_STATUS_PENDING, false, STATUS_PENDING);
        }
        voteRepository.findByRequestedModelIdAndUserId(model.getId(), userId)
            .ifPresent(voteRepository::delete);
        if (voteRepository.countByRequestedModelId(model.getId()) == 0) {
            // The row goes, and with it its license acceptance (the foreign
            // key cascades), so the response reports the row as it was. The
            // license-review notices outlive the row but stop asking: resolve
            // them while the model is still readable, history preserved.
            notificationService.resolveLicenseReviewsForModel(model.getName());
            requestedModelRepository.delete(model);
            // The acceptances go with the row, so nothing is accepted anymore.
            return new RequestedModelResponse(
                model.getId(), model.getName(), 0, false, model.getIsGated(), model.getFirstRequestingTeam(),
                licenseStatusOf(model), false, statusOf(model, false, false));
        }
        return toResponse(model, (int) voteRepository.countByRequestedModelId(model.getId()), false);
    }

    /**
     * Remove the request data of a requested model while keeping its license
     * record. Once a model is served by Logos the request is obsolete, but the
     * license text, use policy and the acceptance rows stay as the audit trail
     * of the agreement, so only the votes go: the registry row — which carries
     * the license data and is what the acceptances point at — is retained.
     *
     * @return the number of votes removed
     */
    @Transactional
    public int deleteRequestData(Integer requestedModelId) {
        RequestedModel model = requireModel(requestedModelId);
        return voteRepository.deleteByRequestedModelId(model.getId());
    }

    /**
     * The Hugging Face precheck gate for a submission. The normalized name is
     * the repository id; {@code reachable} and a decisive {@code model-gated}
     * rejection let the vote through — a gated repository can be pulled once
     * an admin accepts its license, so it is a legitimate request to flag.
     * {@code rejected} for any other reason is a verdict from the Hub,
     * {@code unknown} (Hub timeout, orchestrator unreachable) is not a
     * verdict — both refuse the vote, with a message that tells the user
     * which case they hit.
     *
     * @return true when the Hub found the repository gated, false when it is
     *     reachable
     */
    private boolean requireModelOnHuggingFace(String normalized) {
        HfReachabilityResult reachability = hfReachabilityClient.check(normalized);
        if (HfReachabilityResult.STATUS_REACHABLE.equals(reachability.status())) {
            return false;
        }
        if (HfReachabilityResult.STATUS_REJECTED.equals(reachability.status())) {
            if (HfReachabilityResult.REASON_MODEL_GATED.equals(reachability.reasonCode())) {
                return true;
            }
            throw new ModelNotOnHuggingFaceException(
                "Model not found on Hugging Face. Maybe it is a cloud model (unsupported)?");
        }
        throw new HfReachabilityUnavailableException(
            "Hugging Face did not respond in time. Please try again later.");
    }

    private RequestedModelResponse toResponse(RequestedModel model, int count, boolean hasVoted) {
        boolean globalApproved = model.getId() != null
            && licenseApprovalRepository.existsByRequestedModelIdAndTeamIdIsNull(model.getId());
        Integer firstTeam = model.getFirstRequestingTeam();
        boolean teamApproved = model.getId() != null && firstTeam != null
            && licenseApprovalRepository.existsByRequestedModelIdAndTeamId(model.getId(), firstTeam);
        return new RequestedModelResponse(
            model.getId(), model.getName(), count, hasVoted, model.getIsGated(), firstTeam,
            licenseStatusOf(model), globalApproved, statusOf(model, globalApproved, teamApproved));
    }

    /**
     * The lifecycle status for the model-request table's status column: gated
     * while the repository blocks the central token, accepted once the
     * agreement is accepted by the Logos admin and the requesting team's app
     * admin, and pending until then. The two calibration statuses are
     * reserved — no requested model has a calibration record yet — so they are
     * not emitted today.
     */
    private String statusOf(RequestedModel model, boolean globalApproved, boolean teamApproved) {
        if (Boolean.TRUE.equals(model.getIsGated())) {
            return STATUS_GATED;
        }
        if (teamApproved && (!requireAdminLicenseApproval || globalApproved)) {
            return STATUS_ACCEPTED;
        }
        return STATUS_PENDING;
    }

    /**
     * Record a decisive Hugging Face gating verdict on a registry row that has
     * none yet (the scheduled recheck path). A row that already carries a
     * verdict — for instance one a concurrent vote just wrote — is left
     * untouched.
     *
     * @return the number of rows updated (0 when the row already had a verdict)
     */
    @Transactional
    public int recordGatedVerdictIfAbsent(Integer modelId, Boolean status) {
        return requestedModelRepository.setIsGatedIfNull(modelId, status);
    }

    /**
     * Re-verify every flagged model against Hugging Face and clear the flag
     * from the ones the central HF_TOKEN can see now — the license agreement
     * was accepted since the row was flagged. The Model requests' refresh
     * button calls this before re-reading the list, so an accepted license
     * unflags the row without anyone voting again.
     *
     * The moment a flagged row unflags, the global acceptance is recorded
     * (without a user): accepting the repository's terms on Hugging Face is
     * what granted the central HF_TOKEN access, so the Logos admin would only
     * accept the same agreement a second time in Logos otherwise. The row
     * then shows a tick like a manually accepted one. A vote records the
     * acceptance the same way when its own fresh precheck unflags the row —
     * that transition never reaches this method.
     *
     * Deliberately not transactional around the loop: the prechecks are
     * remote round trips and must not hold a pooled database connection while
     * waiting (the same reason the vote's precheck runs before its
     * transaction). Each flag clear and its approval share a short transaction.
     * Only a positive {@code reachable} verdict
     * unflags: still-gated, not-found and timeout are no answer about the
     * license, so the flag stays until a reachable answer comes.
     *
     * @return the number of rows unflagged (0 when nothing changed)
     */
    public int recheckGatedModels() {
        int cleared = 0;
        for (RequestedModel model : requestedModelRepository.findByIsGatedTrue()) {
            HfReachabilityResult reachability = hfReachabilityClient.check(model.getName());
            if (HfReachabilityResult.STATUS_REACHABLE.equals(reachability.status())
                && recordApprovalIfStillGated(model.getId())) {
                cleared++;
                // The token can read the repository now, so its license is
                // readable for the first time — fetch it (best effort).
                fetchAndStoreLicense(model);
                // The admins' "go request access" task is done: close the
                // gated-model request notifications for this model for all of
                // them, not only the admin whose action cleared the gate.
                notificationService.resolveGatedRequests(model.getName());
                // The gate is cleared because the Logos admin's Hugging Face
                // access took effect, so the model is non-gated now: its
                // requesting team's app admins review the license.
                if (model.getFirstRequestingTeam() != null) {
                    publishTeamLicenseReview(model.getName(), model.getFirstRequestingTeam());
                }
            }
        }
        return cleared;
    }

    private boolean recordApprovalIfStillGated(Integer modelId) {
        return Boolean.TRUE.equals(transactionTemplate.execute(status -> {
            if (requestedModelRepository.clearGatedFlagIfStillSet(modelId) == 0) {
                return false;
            }
            licenseApprovalRepository.recordGlobalApprovalIfAbsent(modelId);
            return true;
        }));
    }

    /**
     * Fetch a model's license best effort — null for a gated model (whose
     * license is only readable after the owner grants access) or when the
     * fetch failed, so the caller can simply skip storing a null.
     */
    private HfLicenseResult fetchLicenseBestEffort(boolean gated, String normalized) {
        if (gated) {
            return null;
        }
        HfLicenseResult fetched = hfLicenseClient.fetch(normalized);
        if (fetched.error() != null) {
            log.info("License fetch for {} will be retried: {}", normalized, fetched.error());
            return null;
        }
        return fetched;
    }

    /**
     * Fetch one model's license — the SPDX expression the model card declares
     * plus the license file's text — and, when the repository publishes one,
     * the acceptable-use policy alongside it, through the orchestrator's
     * central HF_TOKEN, and record both on the row. Only rows without a
     * license yet are written (the update is conditional, so a vote and the
     * recheck racing never clobber each other). A fetch failure leaves the
     * row pending for the next pass — the hourly recheck or the next vote.
     * Never throws.
     *
     * @return true when a license was recorded on a row that had none
     */
    public boolean fetchAndStoreLicense(RequestedModel model) {
        HfLicenseResult license = hfLicenseClient.fetch(model.getName());
        if (license.error() != null) {
            log.info("License fetch for {} will be retried: {}", model.getName(), license.error());
            return false;
        }
        return requestedModelRepository.storeLicenseAndUsePolicyIfAbsent(
            model.getId(), license.licenseId(), license.licenseText(),
            license.usePolicyFile(), license.usePolicyText(), OffsetDateTime.now()) > 0;
    }

    /**
     * Backfill the license of every row the central HF_TOKEN can read but
     * that carries no license yet: rows requested before the license feature,
     * rows whose fetch failed, and rows that unflagged since. Deliberately not
     * transactional around the loop — the fetches are remote round trips, the
     * same reason the gated recheck is not.
     *
     * @return the number of rows a license was recorded on
     */
    public int fetchMissingLicenses() {
        int stored = 0;
        for (RequestedModel model : requestedModelRepository.findByIsGatedFalseAndLicenseFetchedDateIsNull()) {
            if (fetchAndStoreLicense(model)) {
                stored++;
            }
        }
        return stored;
    }

    /**
     * The license state of a registry row: pending while no fetch has run,
     * available when a license exists to accept (the file text, or the SPDX
     * id the model card declares when the repository carries no file),
     * no_license when the repository has no license information at all —
     * which is not "no license needed" but "nothing to accept", so it is
     * flagged for a look rather than treated as accepted.
     */
    public static String licenseStatusOf(RequestedModel model) {
        if (model.getLicenseFetchedDate() == null) {
            return LICENSE_STATUS_PENDING;
        }
        if (model.getLicenseText() != null || model.getLicenseId() != null) {
            return LICENSE_STATUS_AVAILABLE;
        }
        return LICENSE_STATUS_NO_LICENSE;
    }

    /** The model's license as the acceptance dialog renders it. */
    @Transactional(readOnly = true)
    public ModelLicenseResponse license(Integer modelId) {
        RequestedModel model = requireModel(modelId);
        ModelLicenseApproval approval = licenseApprovalRepository
            .findByRequestedModelIdAndTeamIdIsNull(modelId)
            .orElse(null);
        return new ModelLicenseResponse(
            licenseStatusOf(model),
            model.getLicenseId(),
            model.getLicenseText(),
            model.getUsePolicyFile(),
            model.getUsePolicyText(),
            approval != null,
            approval == null ? null : approval.getApprovedAt());
    }

    /**
     * Record the Logos admin's global acceptance of the model's license. Only
     * a model whose license exists can be accepted — the dialog offers the
     * control only then, this is the backstop. Accepting while already
     * accepted (for instance after another admin took over) refreshes who and
     * when; the audit trail is the row, not a flag.
     *
     * While the deployment does not require the admin's acceptance (see the
     * class javadoc), a non-gated model is refused outright: its license is
     * reference material there, so an acceptance would record a state the
     * user interface no longer offers. Gated models keep their acceptance.
     *
     * @throws IllegalArgumentException when the model is unknown, no license
     *     exists to accept, or the deployment does not require the admin's
     *     acceptance for a non-gated model
     */
    @Transactional
    public ModelLicenseResponse approveLicense(Integer modelId, Integer userId) {
        requireUser(userId);
        RequestedModel model = requireModel(modelId);
        // Hold the model's lock across the team-acceptance check and the
        // publication below, so a concurrent team acceptance is seen.
        requestedModelRepository.lockRequestedModel(modelId);
        if (!requireAdminLicenseApproval && !Boolean.TRUE.equals(model.getIsGated())) {
            throw new IllegalArgumentException(
                "The license agreement of a non-gated model is not accepted in Logos — it is "
                    + "shown for reference only.");
        }
        if (!LICENSE_STATUS_AVAILABLE.equals(licenseStatusOf(model))) {
            throw new IllegalArgumentException(
                "The license agreement cannot be accepted: no license information is available for this model yet.");
        }
        ModelLicenseApproval approval = licenseApprovalRepository
            .findByRequestedModelIdAndTeamIdIsNull(modelId)
            .orElseGet(ModelLicenseApproval::new);
        if (approval.getId() == null) {
            approval.setRequestedModelId(modelId);
        }
        approval.setUserId(userId);
        approval.setApprovedAt(OffsetDateTime.now());
        licenseApprovalRepository.save(approval);
        if (!Boolean.TRUE.equals(model.getIsGated())) {
            // The global acceptance is recorded: the admins' review is done, and
            // the requesting team's app admins can now accept for the team.
            notificationService.resolveModelLicenseReviews(model.getName());
            Integer teamId = model.getFirstRequestingTeam();
            // A repeated acceptance must not re-ask a team that already
            // accepted; the check and the publication share the model lock.
            if (teamId != null
                && !licenseApprovalRepository.existsByRequestedModelIdAndTeamId(modelId, teamId)) {
                publishTeamLicenseReview(model.getName(), teamId);
            }
        }
        return license(modelId);
    }

    /**
     * Revoke the Logos admin's acceptance of the model's license — the global
     * row and the team-level acceptances that depend on it, which are void the
     * moment the global acceptance is gone. Idempotent: revoking an absent
     * acceptance is a no-op.
     */
    @Transactional
    public ModelLicenseResponse revokeLicense(Integer modelId) {
        RequestedModel model = requireModel(modelId);
        // Hold the model's lock across the delete so a concurrent team
        // acceptance cannot slip a row in after the global one is gone.
        requestedModelRepository.lockRequestedModel(modelId);
        licenseApprovalRepository.deleteByRequestedModelId(modelId);
        return license(modelId);
    }

    /**
     * The requested models the given team asked for first — the ones whose
     * license that team's app admin handles (see the class javadoc) —
     * most-voted first, alongside the deployment setting. Each entry carries
     * the license state, whether the team already accepted it, and whether
     * the Logos admin's global acceptance exists (while the setting is true,
     * the gate for the team's acceptance).
     *
     * @throws IllegalArgumentException when the caller is not the team's app admin
     */
    public TeamModelRequestsResponse listTeamRequests(Integer teamId, Integer userId) {
        requireTeamAppAdmin(teamId, userId);

        Set<String> available = modelRepository.findAll().stream()
            .map(model -> model.getName().toLowerCase(Locale.ROOT))
            .collect(java.util.stream.Collectors.toCollection(HashSet::new));
        modelAliasRepository.findAll().stream()
            .map(alias -> alias.getAlias().toLowerCase(Locale.ROOT))
            .forEach(available::add);

        Map<Integer, Long> voteCounts = new HashMap<>();
        for (RequestedModelVote vote : voteRepository.findAll()) {
            voteCounts.merge(vote.getRequestedModelId(), 1L, Long::sum);
        }
        // The acceptances from one scan: the Logos admin's global rows
        // (team_id IS NULL) and, per model, the ids of the accepting teams.
        List<ModelLicenseApproval> approvals = licenseApprovalRepository.findAll();
        Set<Integer> globalApprovals = approvals.stream()
            .filter(approval -> approval.getTeamId() == null)
            .map(ModelLicenseApproval::getRequestedModelId)
            .collect(Collectors.toSet());
        Map<Integer, Set<Integer>> teamApprovalsByModel = approvals.stream()
            .filter(approval -> approval.getTeamId() != null)
            .collect(Collectors.groupingBy(ModelLicenseApproval::getRequestedModelId,
                Collectors.mapping(ModelLicenseApproval::getTeamId, Collectors.toSet())));

        List<TeamRequestedModelResponse> models = requestedModelRepository.findAll().stream()
            .filter(model -> teamId.equals(model.getFirstRequestingTeam()))
            .filter(model -> !available.contains(model.getName().toLowerCase(Locale.ROOT)))
            .map(model -> new TeamRequestedModelResponse(
                model.getId(),
                model.getName(),
                voteCounts.getOrDefault(model.getId(), 0L).intValue(),
                model.getIsGated(),
                licenseStatusOf(model),
                teamApprovalsByModel.getOrDefault(model.getId(), Set.of()).contains(teamId),
                globalApprovals.contains(model.getId())))
            .sorted(Comparator
                .comparingInt(TeamRequestedModelResponse::requestCount).reversed()
                .thenComparing(TeamRequestedModelResponse::name, String.CASE_INSENSITIVE_ORDER))
            .toList();
        return new TeamModelRequestsResponse(models, requireAdminLicenseApproval);
    }

    /**
     * The license of a model this team requested, as the team's acceptance
     * dialog renders it: the agreement text, the team's own acceptance
     * ({@code approved}/{@code approvedAt}) and whether the Logos admin's
     * global acceptance exists ({@code adminApproved}).
     *
     * @throws IllegalArgumentException when the caller is not the team's app
     *     admin, or the model is unknown or not the one this team asked for
     *     first
     */
    @Transactional(readOnly = true)
    public TeamModelLicenseResponse teamLicense(Integer teamId, Integer modelId, Integer userId) {
        requireTeamAppAdmin(teamId, userId);
        RequestedModel model = requireTeamModel(teamId, modelId);
        ModelLicenseApproval approval = licenseApprovalRepository
            .findByRequestedModelIdAndTeamId(modelId, teamId)
            .orElse(null);
        return new TeamModelLicenseResponse(
            licenseStatusOf(model),
            model.getLicenseId(),
            model.getLicenseText(),
            model.getUsePolicyFile(),
            model.getUsePolicyText(),
            approval != null,
            approval == null ? null : approval.getApprovedAt(),
            licenseApprovalRepository.existsByRequestedModelIdAndTeamIdIsNull(modelId));
    }

    /**
     * Record the team's app-admin acceptance of the model's license — the
     * per-team row next to the Logos admin's global one.
     *
     * Only the team that first requested the model accepts it, and only its
     * app admin (a team owner): the deployment bypasses the Logos admin
     * entirely while the setting is false, and — while it is true — the team
     * accepts only after the Logos admin's global acceptance exists. Gated
     * models are not accepted by teams at all: the Logos admin handles them.
     * Only a model whose license exists can be accepted — the dialog offers
     * the control only then, this is the backstop. Accepting while already
     * accepted refreshes who and when; the audit trail is the row, not a
     * flag.
     *
     * @throws IllegalArgumentException when the caller is not the team's app
     *     admin, the model is unknown or not the one this team asked for
     *     first, it is gated, no license exists to accept, or the Logos
     *     admin's acceptance is still missing while the deployment requires
     *     it
     */
    @Transactional
    public TeamModelLicenseResponse approveTeamLicense(Integer teamId, Integer modelId, Integer userId) {
        requireTeamAppAdmin(teamId, userId);
        RequestedModel model = requireTeamModel(teamId, modelId);
        // Hold the model's lock across the check and the write so a concurrent
        // global revocation cannot remove the acceptance this row depends on
        // between the two, leaving a team acceptance with no global one.
        requestedModelRepository.lockRequestedModel(modelId);
        if (Boolean.TRUE.equals(model.getIsGated())) {
            throw new IllegalArgumentException(
                "The license agreement of a gated model is accepted by the Logos admin, not by a team.");
        }
        if (requireAdminLicenseApproval
            && !licenseApprovalRepository.existsByRequestedModelIdAndTeamIdIsNull(modelId)) {
            throw new IllegalArgumentException(
                "The license agreement cannot be accepted before the Logos admin's acceptance.");
        }
        if (!LICENSE_STATUS_AVAILABLE.equals(licenseStatusOf(model))) {
            throw new IllegalArgumentException(
                "The license agreement cannot be accepted: no license information is available for this model yet.");
        }
        ModelLicenseApproval approval = licenseApprovalRepository
            .findByRequestedModelIdAndTeamId(modelId, teamId)
            .orElseGet(ModelLicenseApproval::new);
        if (approval.getId() == null) {
            approval.setRequestedModelId(modelId);
            approval.setTeamId(teamId);
        }
        approval.setUserId(userId);
        approval.setApprovedAt(OffsetDateTime.now());
        licenseApprovalRepository.save(approval);
        // The team's acceptance is recorded: the rest of the team's app admins
        // no longer need to act, offline included.
        notificationService.resolveTeamLicenseReviews(model.getName(), teamId);
        return teamLicense(teamId, modelId, userId);
    }

    /** Notify the requesting team's app admins that a model's license awaits their acceptance. */
    private void publishTeamLicenseReview(String modelName, Integer teamId) {
        List<Integer> owners = teamMemberRepository.findActiveOwnerIds(teamId);
        if (owners.isEmpty()) {
            return;
        }
        String teamName = teamRepository.findById(teamId).map(Team::getName).orElse(null);
        String body = teamName == null
            ? "Review and accept the license of " + modelName + " for your team."
            : "Review and accept the license of " + modelName + " for your team " + teamName + ".";
        notificationService.publish(
            NotificationType.team_model_license_review,
            "License review requested",
            body,
            Map.of("model", modelName, "team_id", teamId),
            owners.stream().map(NotificationTargetDTO::user).toList());
    }

    /**
     * The model a team license call targets: it must exist and be one this
     * team asked for first — only that team's app admin accepts its license.
     */
    private RequestedModel requireTeamModel(Integer teamId, Integer modelId) {
        RequestedModel model = requireModel(modelId);
        if (!teamId.equals(model.getFirstRequestingTeam())) {
            throw new IllegalArgumentException(
                "Only the team that first requested a model accepts its license.");
        }
        return model;
    }

    /**
     * A team's license is accepted by its app admin — a team owner. The
     * deployment deliberately bypasses the Logos admin for this step, so the
     * check is ownership, not a role: a Logos admin who is not an owner of
     * the team cannot accept for it.
     *
     * @throws IllegalArgumentException when no team is given or the caller is
     *     not an owner of it
     */
    private void requireTeamAppAdmin(Integer teamId, Integer userId) {
        if (teamId == null) {
            throw new IllegalArgumentException("A team is required.");
        }
        requireUser(userId);
        if (!teamMemberRepository.isOwner(teamId, userId)) {
            throw new IllegalArgumentException(
                "Only the app admin of the requesting team can accept its model licenses.");
        }
    }

    private RequestedModel requireModel(Integer modelId) {
        if (modelId == null) {
            throw new IllegalArgumentException("A model id is required.");
        }
        return requestedModelRepository.findById(modelId)
            .orElseThrow(() -> new IllegalArgumentException("Unknown requested model."));
    }

    /**
     * Whether the name is already served by Logos, either as a model name or
     * as an alias of one — in either case it is not something to request.
     */
    private boolean isAlreadyAvailable(String name) {
        return modelRepository.existsByNameIgnoreCase(name)
            || modelAliasRepository.existsByAliasIgnoreCase(name);
    }

    private void requireUser(Integer userId) {
        if (userId == null) {
            throw new IllegalArgumentException("No user context.");
        }
    }

    /**
     * The request names the team the model is wanted for (its app admin
     * later accepts a gated model's license), so the caller must be a member
     * of it — the user interface only offers their own teams; this is the
     * server-side backstop.
     */
    private void requireRequestingTeam(Integer userId, Integer teamId) {
        if (teamId == null) {
            throw new IllegalArgumentException("A requesting team is required.");
        }
        if (!teamMemberRepository.isMember(teamId, userId)) {
            throw new IllegalArgumentException(
                "You can only request a model for one of your own teams.");
        }
    }

    /**
     * Canonical form of a submitted name: surrounding whitespace stripped and
     * a leading {@code https://huggingface.co/} URL prefix removed, so a model
     * submitted by its Hugging Face URL is processed under its plain
     * {@code provider/model} name.
     */
    private String normalizeName(String name) {
        String trimmed = name.strip();
        return trimmed.startsWith(HUGGINGFACE_URL_PREFIX)
            ? trimmed.substring(HUGGINGFACE_URL_PREFIX.length())
            : trimmed;
    }
}
