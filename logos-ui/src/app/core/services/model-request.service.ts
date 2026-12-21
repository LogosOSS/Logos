import { Injectable, inject } from '@angular/core';
import { HttpClient } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';

/**
 * The license state of a requested model: not fetched yet (pending — while a
 * model is gated the license is not readable, and a failed fetch retries on
 * the recheck), a license exists to accept (available), or the repository
 * carries no license information at all (no_license).
 */
export type LicenseStatus = 'pending' | 'available' | 'no_license';

/**
 * One requested model, as the webservice reports it: the registry row id, the
 * model name, how many users have voted for it, and whether the caller has.
 * The keys mirror the columns of the `requested_models` / `requested_model_votes`
 * tables (the webservice serializes in snake_case).
 */
/**
 * The lifecycle status of a requested model: gated while the repository blocks
 * the central token, pending until the agreement is accepted, accepted once the
 * Logos admin and the requesting team's app admin accepted it. The two
 * calibration statuses are reserved for when calibration data exists.
 */
export type ModelRequestStatus =
  | 'gated'
  | 'pending'
  | 'accepted'
  | 'calibration_running'
  | 'calibration_failed';

export interface ModelRequest {
  id: number;
  name: string;
  request_count: number;
  has_voted: boolean;
  is_gated: boolean | null;
  /** The team that first requested the model; null until a vote named one. */
  first_requesting_team: number | null;
  license_status: LicenseStatus;
  /** The Logos admin's acceptance of the model's license. */
  license_approved: boolean;
  status: ModelRequestStatus;
}

/**
 * The model-request listing as the webservice reports it: the requested
 * models, and whether the Logos admin still records the license acceptances
 * (the webservice's REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL setting, true while
 * unset). While it is false, a non-gated model's license is reference
 * material — shown, not accepted.
 */
export interface ModelRequestsResponse {
  models: ModelRequest[];
  require_admin_license_approval: boolean;
}

/**
 * A requested model as the requesting team's Models tab reports it: the
 * registry row id, the model name, how many users have voted for it, whether
 * the repository is gated, and the license state. `license_approved` is the
 * team's own app-admin acceptance; `admin_license_approved` the Logos
 * admin's global one — while the deployment requires it, the team's
 * acceptance comes after it, so the waiting state is shown until it exists.
 */
export interface TeamModelRequest {
  id: number;
  name: string;
  request_count: number;
  is_gated: boolean | null;
  license_status: LicenseStatus;
  /** The team's own app-admin acceptance of the model's license. */
  license_approved: boolean;
  /** The Logos admin's global acceptance of the model's license. */
  admin_license_approved: boolean;
}

/**
 * The requesting team's model requests as the webservice reports them: the
 * models the team asked for first, and whether the Logos admin still records
 * the license acceptances (true while unset) — i.e. whether the team's
 * acceptance comes after the global one or is the only one.
 */
export interface TeamModelRequestsResponse {
  models: TeamModelRequest[];
  require_admin_license_approval: boolean;
}

/** The stored license as the team's acceptance dialog renders it. */
export interface TeamModelLicense {
  status: LicenseStatus;
  license_id: string | null;
  license_text: string | null;
  use_policy_file: string | null;
  use_policy_text: string | null;
  /** The team's own app-admin acceptance. */
  approved: boolean;
  approved_at: string | null;
  /** The Logos admin's global acceptance (must exist first while required). */
  admin_approved: boolean;
}

/** The stored license of a requested model, as the acceptance dialog renders it. */
export interface ModelLicense {
  status: LicenseStatus;
  /** The SPDX expression the model card declares; null when there is none. */
  license_id: string | null;
  /** The license file's text; null when the repository carries no file. */
  license_text: string | null;
  /** The repository file the use policy was read from; null when the repository publishes none. */
  use_policy_file: string | null;
  /** The use policy's text; null when the repository publishes none. */
  use_policy_text: string | null;
  approved: boolean;
  approved_at: string | null;
}

/**
 * Data access for the model-request voting section (embedded in the Models
 * page).
 *
 * A model request is a vote for a model Logos does not serve yet — a demand
 * signal, not a configuration change. Each user gets one vote per model; they
 * can take it back (undo) and cast it again. The listing shows what everyone
 * has voted for, with the caller's own vote state.
 */
@Injectable({ providedIn: 'root' })
export class ModelRequestService {
  private http = inject(HttpClient);

  list(): Promise<ModelRequestsResponse> {
    return firstValueFrom(this.http.post<ModelRequestsResponse>('/api/logosdb/get_model_requests', {}));
  }

  /**
   * Every model name Logos serves — the whole catalogue, not just the
   * caller's team's models — for the name field's suggestions.
   */
  modelNames(): Promise<string[]> {
    return firstValueFrom(this.http.post<string[]>('/api/logosdb/get_model_names', {}));
  }

  /**
   * Re-verify every flagged model against Hugging Face so a license accepted
   * since the flag was set clears it. Call it before {@link list} on a
   * refresh; a failure there must not prevent the list from loading.
   */
  recheckGated(): Promise<void> {
    return firstValueFrom(this.http.post<void>('/api/logosdb/recheck_model_requests', {}));
  }

  /**
   * Cast the caller's vote for a model, naming the team it is wanted for (a
   * no-op if they already voted).
   */
  vote(name: string, teamId: number): Promise<ModelRequest> {
    return firstValueFrom(
      this.http.post<ModelRequest>('/api/logosdb/add_model_request', { name, team_id: teamId }),
    );
  }

  /** Take the caller's vote back for a model (idempotent). */
  undoVote(name: string): Promise<ModelRequest> {
    return firstValueFrom(
      this.http.post<ModelRequest>('/api/logosdb/remove_model_request', { name }),
    );
  }

  /** The model's license — state, SPDX id and text — for the acceptance dialog. */
  getLicense(modelId: number): Promise<ModelLicense> {
    return firstValueFrom(this.http.post<ModelLicense>('/api/logosdb/get_model_license', { model_id: modelId }));
  }

  /**
   * Record the Logos admin's global acceptance of the model's license. Only a
   * model whose license is available can be accepted (400 otherwise);
   * accepting again refreshes who and when.
   */
  approveLicense(modelId: number): Promise<ModelLicense> {
    return firstValueFrom(
      this.http.post<ModelLicense>('/api/logosdb/approve_model_license', { model_id: modelId }),
    );
}

  /** The models the team asked for first — the ones its app admin accepts. */
  listTeamRequests(teamId: number): Promise<TeamModelRequestsResponse> {
    return firstValueFrom(
      this.http.post<TeamModelRequestsResponse>('/api/logosdb/get_team_model_requests', {
        team_id: teamId,
      }),
    );
  }

  /**
   * The model's license — state, SPDX id and text, the team's acceptance and
   * the Logos admin's — for the team's acceptance dialog.
   */
  getTeamLicense(teamId: number, modelId: number): Promise<TeamModelLicense> {
    return firstValueFrom(
      this.http.post<TeamModelLicense>('/api/logosdb/get_team_model_license', {
        team_id: teamId,
        model_id: modelId,
      }),
    );
  }

  /**
   * Record the team's app-admin acceptance of the model's license. Only a
   * non-gated model whose license is available can be accepted (400
   * otherwise), and — while the deployment requires it — only after the
   * Logos admin's acceptance exists; accepting again refreshes who and when.
   */
  approveTeamLicense(teamId: number, modelId: number): Promise<TeamModelLicense> {
    return firstValueFrom(
      this.http.post<TeamModelLicense>('/api/logosdb/approve_team_model_license', {
        team_id: teamId,
        model_id: modelId,
      }),
    );
  }
}
