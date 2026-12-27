package de.tum.cit.aet.logos.logoswebservice.configuration.controller;

import java.util.List;

import org.springframework.http.ResponseEntity;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestAttribute;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RestController;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelLicenseRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelLicenseResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.ModelRequestsResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.RemoveModelRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.RequestedModelResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.SubmitModelRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamModelLicenseDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamModelLicenseResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamModelRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.configuration.dto.TeamModelRequestsResponse;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.RequestedModelHfRechecker;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.RequestedModelService;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;

/**
 * The model-request voting page (embedded in the Models view): vote for a model
 * Logos does not serve yet, take the vote back, and see what everyone has voted
 * for.
 *
 * It is open to every authenticated role (like the model list), since
 * anyone with an account may want a model that is not on the platform yet. The
 * voter is the authenticated user, so "one vote per user per model" and undo
 * are keyed to them.
 */
@RestController
@RequestMapping("/logosdb")
public class ModelRequestController {

    private final RequestedModelService requestedModelService;
    private final RequestedModelHfRechecker hfStatusRechecker;

    public ModelRequestController(RequestedModelService requestedModelService,
                                  RequestedModelHfRechecker hfStatusRechecker) {
        this.requestedModelService = requestedModelService;
        this.hfStatusRechecker = hfStatusRechecker;
    }

    /**
     * The requested models — most-voted first, with the caller's vote state —
     * alongside the deployment setting for the license acceptance (the
     * REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL environment variable, true by
     * default), so the user interface can offer the non-gated licenses
     * read-only while the setting is off.
     */
    @PostMapping("/get_model_requests")
    public ResponseEntity<ModelRequestsResponse> getModelRequests(
            @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.list(auth.userId()));
    }

    /**
     * Every model name Logos serves, for the request form's name suggestions:
     * the suggestions should point at a model that already exists even when the
     * caller's team cannot use it, so this reads the whole catalogue rather
     * than the caller's own model access.
     */
    @PostMapping("/get_model_names")
    public ResponseEntity<List<String>> getModelNames() {
        return ResponseEntity.ok(requestedModelService.catalogModelNames());
    }

    /**
     * Run the full Hugging Face recheck — the same pass the hourly schedule
     * runs: the unverified rows get a verdict, the flagged models are cleared
     * where the license for has been accepted, and the readable models
     * without a license get one fetched. The Model requests' refresh button
     * calls this before re-reading the list, so a freshly accepted license
     * unflags the row — and its license becomes visible — without anyone
     * voting again.
     *
     * Refreshes and the schedule share one pass: a refresh that lands while a
     * pass is already in flight reuses it (waiting for it to finish) instead
     * of running a second one alongside it.
     */
    @PostMapping("/recheck_model_requests")
    public ResponseEntity<Void> recheckModelRequests() {
        hfStatusRechecker.recheck();
        return ResponseEntity.ok().build();
    }

    /** The model's license — state, SPDX id and text — for the acceptance dialog. */
    @PostMapping("/get_model_license")
    public ResponseEntity<ModelLicenseResponse> getModelLicense(@RequestBody ModelLicenseRequestDTO req,
                                                                @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.license(req.modelId()));
    }

    /**
     * Record the Logos admin's global acceptance of the model's license. Only
     * a model whose license is available can be accepted (400 otherwise);
     * accepting again refreshes who and when.
     */
    @PostMapping("/approve_model_license")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<ModelLicenseResponse> approveModelLicense(@RequestBody ModelLicenseRequestDTO req,
                                                                    @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.approveLicense(req.modelId(), auth.userId()));
    }

    /**
     * Revoke the Logos admin's acceptance of the model's license — and the
     * team acceptances that depend on it. Idempotent.
     */
    @PostMapping("/revoke_model_license")
    @PreAuthorize("hasAuthority('" + Role.Names.LOGOS_ADMIN + "')")
    public ResponseEntity<ModelLicenseResponse> revokeModelLicense(@RequestBody ModelLicenseRequestDTO req) {
        return ResponseEntity.ok(requestedModelService.revokeLicense(req.modelId()));
    }

    /**
     * The requested models the team asked for first, as the team's app admin
     * sees them on the team's Models tab: the license state, whether the team
     * already accepted it and whether the Logos admin's global acceptance
     * exists, alongside the deployment setting. Only the team's app admin (an
     * owner) may list them (400 otherwise).
     */
    @PostMapping("/get_team_model_requests")
    public ResponseEntity<TeamModelRequestsResponse> getTeamModelRequests(@RequestBody TeamModelRequestDTO req,
                                                                          @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.listTeamRequests(req.teamId(), auth.userId()));
    }

    /**
     * The model's license — state, SPDX id and text, the team's acceptance
     * and the Logos admin's — for the team's acceptance dialog.
     */
    @PostMapping("/get_team_model_license")
    public ResponseEntity<TeamModelLicenseResponse> getTeamModelLicense(@RequestBody TeamModelLicenseDTO req,
                                                                        @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.teamLicense(req.teamId(), req.modelId(), auth.userId()));
    }

    /**
     * Record the team's app-admin acceptance of the model's license. Only the
     * owner of the team that first requested the model may accept it (400
     * otherwise), only a non-gated model whose license is available, and —
     * while the deployment requires the Logos admin's acceptance — only after
     * it exists. Accepting again refreshes who and when.
     */
    @PostMapping("/approve_team_model_license")
    public ResponseEntity<TeamModelLicenseResponse> approveTeamModelLicense(@RequestBody TeamModelLicenseDTO req,
                                                                            @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.approveTeamLicense(req.teamId(), req.modelId(), auth.userId()));
    }

    /**
     * Cast the caller's vote for a model, naming the team it is wanted for.
     * The service's outcomes are mapped to HTTP in
     * {@link ModelRequestExceptionHandler}: 409 when the model is already
     * served by Logos, 400 when the name is invalid, when no team is given
     * or the caller is not a member of it, or when the Hugging Face precheck
     * does not find the repository, and 503 when the precheck could not be
     * performed (the user should retry). Re-voting an already-voted model is
     * a no-op.
     */
    @PostMapping("/add_model_request")
    public ResponseEntity<RequestedModelResponse> addModelRequest(@RequestBody SubmitModelRequestDTO req,
                                                                  @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.vote(auth.userId(), req.name(), req.teamId()));
    }

    /** Take the caller's vote back for a model. Idempotent. */
    @PostMapping("/remove_model_request")
    public ResponseEntity<RequestedModelResponse> removeModelRequest(@RequestBody RemoveModelRequestDTO req,
                                                                     @RequestAttribute("authContext") AuthContext auth) {
        return ResponseEntity.ok(requestedModelService.undo(auth.userId(), req.name()));
    }
}
