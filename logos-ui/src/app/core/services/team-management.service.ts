import { Injectable, inject } from '@angular/core';
import { HttpClient } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import {
  AnalyzeAllResult,
  Team, AdminUser, TeamDetail, TeamMember, TeamApiKey,
  ProviderItem, ProviderModelItem, TeamModelPermission, TeamLimitsPayload, EffectiveModelDeployment,
  TeamProviderBudget,
  ApiKeyUpdatePayload, CreateApiKeyPayload, MyTeam, TeamRepository,
  TeamRepositoryPayload, TeamWorkflowsResponse, ReviewRecommendationPayload,
  StoreDeployKeyPayload, AiLlmCallRecommendation, AiWorkflow, TeamPrivacy,
} from '../../shared/models/team.model';

/** One provider of the catalog that the custom permissions of an API key can include. */
export interface PermissionCatalogProvider {
  id: number;
  name: string;
  cloud?: boolean;
  shared_local?: boolean;
  models: { model_id: number; model_name: string }[];
}

/** One synced cloud deployment that automatic access adds to the team defaults. */
export interface AutoAllowedModel {
  model_id: number;
  model_name: string;
  provider_id: number;
  provider_name: string;
}

export interface CustomKeyPermissions {
  provider_ids: number[];
  model_ids: number[];
  all_local_providers: boolean;
  all_synced_model_provider_ids: number[];
}

/**
 * One model alias that a team or a custom-permission key can be granted.
 * The grant follows the alias to the model that currently carries it.
 * `in_scope` is false when that model is outside the team's privacy scope:
 * a new grant is refused, an existing grant can still be revoked.
 */
export interface AliasCatalogEntry {
  alias_id: number;
  alias: string;
  model_id: number;
  model_name: string;
  in_scope: boolean;
}

export interface TeamMembersResponse {
  team: TeamDetail;
  members: TeamMember[];
}

@Injectable({ providedIn: 'root' })
export class TeamManagementService {
  private http = inject(HttpClient);

  // ── List page ──────────────────────────────────────────────────────────────
  getTeams(): Promise<Team[]> {
    return firstValueFrom(this.http.get<Team[]>('/api/teams'));
  }

  createTeam(name: string, ownerIds: number[], privacy: TeamPrivacy): Promise<Team> {
    return firstValueFrom(this.http.post<Team>('/api/teams', { name, owner_ids: ownerIds, privacy_scope: privacy }));
  }

  updateTeamPrivacy(teamId: number, privacy: TeamPrivacy): Promise<void> {
    return firstValueFrom(this.http.patch<void>(`/api/teams/${teamId}/privacy`, { privacy_scope: privacy }));
  }

  getTeamPermissionCatalog(teamId: number): Promise<PermissionCatalogProvider[]> {
    return firstValueFrom(this.http.get<PermissionCatalogProvider[]>(`/api/admin/teams/${teamId}/permission-catalog`));
  }

  /** Public stats categories other teams already use, for the category picker. */
  getPublicCategories(): Promise<string[]> {
    return firstValueFrom(this.http.get<string[]>('/api/teams/public-categories'));
  }

  deleteTeam(id: number): Promise<void> {
    return firstValueFrom(this.http.delete<void>(`/api/teams/${id}`));
  }

  getAdminUsers(): Promise<AdminUser[]> {
    return firstValueFrom(this.http.get<AdminUser[]>('/api/users/admins'));
  }

  // ── Detail page ────────────────────────────────────────────────────────────
  getTeamWithMembers(teamId: number): Promise<TeamMembersResponse> {
    return firstValueFrom(this.http.get<TeamMembersResponse>(`/api/teams/${teamId}/members`));
  }

  renameTeam(teamId: number, name: string): Promise<{ name: string }> {
    return firstValueFrom(this.http.patch<{ name: string }>(`/api/teams/${teamId}/name`, { name }));
  }

  updateTeamLimits(teamId: number, payload: TeamLimitsPayload): Promise<void> {
    return firstValueFrom(this.http.patch<void>(`/api/teams/${teamId}`, payload));
  }

  getTeamProviderBudgets(teamId: number): Promise<TeamProviderBudget[]> {
    return firstValueFrom(
      this.http.get<TeamProviderBudget[]>(`/api/admin/teams/${teamId}/provider-budgets`),
    );
  }

  upsertTeamProviderBudget(
    teamId: number,
    providerId: number,
    monthlyBudgetMicroCents: number | null,
  ): Promise<TeamProviderBudget> {
    return firstValueFrom(
      this.http.put<TeamProviderBudget>(
        `/api/admin/teams/${teamId}/provider-budgets/${providerId}`,
        { monthly_budget_micro_cents: monthlyBudgetMicroCents },
      ),
    );
  }

  deleteTeamProviderBudget(teamId: number, providerId: number): Promise<void> {
    return firstValueFrom(
      this.http.delete<void>(`/api/admin/teams/${teamId}/provider-budgets/${providerId}`),
    );
  }

  /** Sets the queue priority of a team's traffic (logos_admin only); null unsets it. */
  updateTeamPriority(teamId: number, priority: number | null): Promise<void> {
    return firstValueFrom(this.http.patch<void>(`/api/teams/${teamId}/priority`, { priority }));
  }

  getTeamApiKeys(teamId: number): Promise<TeamApiKey[]> {
    return firstValueFrom(this.http.get<TeamApiKey[]>(`/api/admin/teams/${teamId}/api-keys`));
  }

  getTeamRepositories(teamId: number): Promise<TeamRepository[]> {
    return firstValueFrom(this.http.get<TeamRepository[]>(`/api/admin/teams/${teamId}/repositories`));
  }

  createTeamRepository(teamId: number, payload: TeamRepositoryPayload): Promise<TeamRepository> {
    return firstValueFrom(
      this.http.post<TeamRepository>(`/api/admin/teams/${teamId}/repositories`, payload),
    );
  }

  updateTeamRepository(
    teamId: number,
    linkId: number,
    payload: Partial<TeamRepositoryPayload>,
  ): Promise<TeamRepository> {
    return firstValueFrom(
      this.http.patch<TeamRepository>(`/api/admin/teams/${teamId}/repositories/${linkId}`, payload),
    );
  }

  deleteTeamRepository(teamId: number, linkId: number): Promise<void> {
    return firstValueFrom(
      this.http.delete<void>(`/api/admin/teams/${teamId}/repositories/${linkId}`),
    );
  }

  getTeamWorkflows(teamId: number): Promise<TeamWorkflowsResponse> {
    return firstValueFrom(
      this.http.get<TeamWorkflowsResponse>(`/api/admin/teams/${teamId}/workflows`),
    );
  }

  analyzeRepositoryAgent(teamId: number, linkId: number): Promise<unknown> {
    return firstValueFrom(
      this.http.post(`/api/admin/teams/${teamId}/repositories/${linkId}/analyze/agent`, {}),
    );
  }

  /** Queue an agent analysis of linked repositories with automatic analysis enabled (Logos Admins). */
  analyzeAllRepositories(): Promise<AnalyzeAllResult> {
    return firstValueFrom(this.http.post<AnalyzeAllResult>('/api/admin/repositories/analyze', {}));
  }

  /** Record which model a recommended call site uses; null clears it. */
  setRecommendationModel(
    teamId: number,
    recId: number,
    model: string | null,
  ): Promise<AiLlmCallRecommendation> {
    return firstValueFrom(
      this.http.put<AiLlmCallRecommendation>(
        `/api/admin/teams/${teamId}/recommendations/${recId}/model`,
        { model },
      ),
    );
  }

  /** Save an owner-edited Mermaid activity diagram. */
  setWorkflowDiagram(
    teamId: number,
    workflowId: number,
    diagramMermaid: string,
  ): Promise<AiWorkflow> {
    return firstValueFrom(
      this.http.put<AiWorkflow>(`/api/admin/teams/${teamId}/workflows/${workflowId}/diagram`, {
        diagram_mermaid: diagramMermaid,
      }),
    );
  }

  /** Accept or dismiss an agent diagram proposal on an owner-edited workflow. */
  reviewWorkflowDiagramProposal(
    teamId: number,
    workflowId: number,
    action: 'accept' | 'dismiss',
  ): Promise<AiWorkflow> {
    return firstValueFrom(
      this.http.post<AiWorkflow>(
        `/api/admin/teams/${teamId}/workflows/${workflowId}/diagram/proposal`,
        { action },
      ),
    );
  }

  reviewRecommendation(
    teamId: number,
    recId: number,
    payload: ReviewRecommendationPayload,
  ): Promise<AiLlmCallRecommendation> {
    return firstValueFrom(
      this.http.post<AiLlmCallRecommendation>(
        `/api/admin/teams/${teamId}/recommendations/${recId}/review`,
        payload,
      ),
    );
  }

  storeRepositoryCredentials(
    teamId: number,
    linkId: number,
    payload: StoreDeployKeyPayload,
  ): Promise<{ has_credentials: boolean; public_key_fingerprint?: string }> {
    return firstValueFrom(
      this.http.put<{ has_credentials: boolean; public_key_fingerprint?: string }>(
        `/api/admin/teams/${teamId}/repositories/${linkId}/credentials`,
        payload,
      ),
    );
  }

  revokeRepositoryCredentials(teamId: number, linkId: number): Promise<void> {
    return firstValueFrom(
      this.http.delete<void>(`/api/admin/teams/${teamId}/repositories/${linkId}/credentials`),
    );
  }

  getTeamModelPermissions(teamId: number): Promise<number[]> {
    return firstValueFrom(this.http.get<number[]>(`/api/admin/teams/${teamId}/model-permissions`));
  }

  setTeamModelPermissions(teamId: number, modelIds: number[]): Promise<void> {
    return firstValueFrom(this.http.put<void>(`/api/admin/teams/${teamId}/model-permissions`, { model_ids: modelIds }));
  }

  getTeamProviderPermissions(teamId: number, effective = false): Promise<number[]> {
    const path = `/api/admin/teams/${teamId}/provider-permissions`;
    return firstValueFrom(this.http.get<number[]>(effective ? `${path}?effective=true` : path));
  }

  setTeamProviderPermissions(teamId: number, providerIds: number[]): Promise<void> {
    return firstValueFrom(this.http.put<void>(`/api/admin/teams/${teamId}/provider-permissions`, { provider_ids: providerIds }));
  }

  setTeamModelGrant(teamId: number, modelId: number, enabled: boolean): Promise<void> {
    return firstValueFrom(this.http.put<void>(`/api/admin/teams/${teamId}/model-permissions/${modelId}`, { enabled }));
  }

  getTeamAliasCatalog(teamId: number): Promise<AliasCatalogEntry[]> {
    return firstValueFrom(
      this.http.get<AliasCatalogEntry[]>(`/api/admin/teams/${teamId}/permission-catalog/aliases`),
    );
  }

  getTeamAliasPermissions(teamId: number): Promise<number[]> {
    return firstValueFrom(this.http.get<number[]>(`/api/admin/teams/${teamId}/alias-permissions`));
  }

  setTeamAliasGrant(teamId: number, aliasId: number, enabled: boolean): Promise<void> {
    return firstValueFrom(
      this.http.put<void>(`/api/admin/teams/${teamId}/alias-permissions/${aliasId}`, { enabled }),
    );
  }

  getTeamAllLocalProviders(teamId: number): Promise<{ enabled: boolean }> {
    return firstValueFrom(this.http.get<{ enabled: boolean }>(`/api/admin/teams/${teamId}/all-local-providers`));
  }

  setTeamAllLocalProviders(teamId: number, enabled: boolean): Promise<void> {
    return firstValueFrom(this.http.put<void>(`/api/admin/teams/${teamId}/all-local-providers`, { enabled }));
  }

  setSingleKeyGrant(keyId: number, kind: 'model' | 'provider', id: number, enabled: boolean): Promise<void> {
    return firstValueFrom(this.http.put<void>(`/api/admin/api-keys/${keyId}/${kind}-permissions/${id}`, { enabled }));
  }

  getTeamCloudAutoAccess(teamId: number): Promise<number[]> {
    return firstValueFrom(this.http.get<number[]>(`/api/admin/teams/${teamId}/cloud-model-auto-access`));
  }

  /** Models the team defaults include through **Allow all synced models**, without an individual grant. */
  getTeamAutoAllowedModels(teamId: number): Promise<AutoAllowedModel[]> {
    return firstValueFrom(this.http.get<AutoAllowedModel[]>(`/api/admin/teams/${teamId}/auto-allowed-models`));
  }

  setTeamCloudAutoAccess(teamId: number, providerId: number, enabled: boolean): Promise<void> {
    const path = `/api/admin/teams/${teamId}/cloud-model-auto-access/${providerId}`;
    return firstValueFrom(this.http.put<void>(path, { enabled }));
  }

  /** Atomic single-grant add (model access page) — no full-set replacement. */
  addTeamProviderPermission(teamId: number, providerId: number): Promise<void> {
    return firstValueFrom(this.http.post<void>(`/api/admin/teams/${teamId}/provider-permissions/${providerId}`, {}));
  }

  /** Atomic single-grant removal (model access page) — no full-set replacement. */
  removeTeamProviderPermission(teamId: number, providerId: number): Promise<void> {
    return firstValueFrom(this.http.delete<void>(`/api/admin/teams/${teamId}/provider-permissions/${providerId}`));
  }

  getAllProviders(): Promise<ProviderItem[]> {
    return firstValueFrom(this.http.post<ProviderItem[]>('/api/logosdb/get_providers', {}));
  }

  getProviderModels(providerId: number): Promise<ProviderModelItem[]> {
    return firstValueFrom(this.http.post<ProviderModelItem[]>('/api/logosdb/get_provider_models', { provider_id: providerId }));
  }

  getAllUsers(): Promise<AdminUser[]> {
    return firstValueFrom(this.http.get<AdminUser[]>('/api/users'));
  }

  addTeamMember(teamId: number, user: number | string, role: 'owner' | 'member'): Promise<void> {
    const body: Record<string, unknown> = typeof user === 'number' ? { user_id: user } : { email: user.trim() };
    if (role === 'owner') body['is_owner'] = true;
    return firstValueFrom(this.http.post<void>(`/api/teams/${teamId}/members`, body));
  }

  removeTeamMember(teamId: number, userId: number): Promise<void> {
    return firstValueFrom(this.http.delete<void>(`/api/teams/${teamId}/members/${userId}`));
  }

  updateTeamMemberOwner(teamId: number, userId: number, isOwner: boolean): Promise<void> {
    return firstValueFrom(
      this.http.patch<void>(`/api/teams/${teamId}/members/${userId}`, { is_owner: isOwner }),
    );
  }

  // ── API key editing ────────────────────────────────────────────────────────
  updateApiKey(keyId: number, payload: ApiKeyUpdatePayload): Promise<void> {
    return firstValueFrom(this.http.patch<void>(`/api/admin/api-keys/${keyId}`, payload));
  }

  /** Every provider with its models, for choosing the custom permissions of the key. */
  getApiKeyPermissionCatalog(keyId: number): Promise<PermissionCatalogProvider[]> {
    return firstValueFrom(
      this.http.get<PermissionCatalogProvider[]>(`/api/admin/api-keys/${keyId}/permission-catalog`),
    );
  }

  getApiKeyAliasCatalog(keyId: number): Promise<AliasCatalogEntry[]> {
    return firstValueFrom(
      this.http.get<AliasCatalogEntry[]>(`/api/admin/api-keys/${keyId}/permission-catalog/aliases`),
    );
  }

  getApiKeyAliasPermissions(keyId: number): Promise<number[]> {
    return firstValueFrom(this.http.get<number[]>(`/api/admin/api-keys/${keyId}/alias-permissions`));
  }

  setApiKeyAliasGrant(keyId: number, aliasId: number, enabled: boolean): Promise<void> {
    return firstValueFrom(
      this.http.put<void>(`/api/admin/api-keys/${keyId}/alias-permissions/${aliasId}`, { enabled }),
    );
  }

  getKeyEffectiveModelDeployments(keyId: number): Promise<EffectiveModelDeployment[]> {
    return firstValueFrom(this.http.get<EffectiveModelDeployment[]>(
      `/api/admin/api-keys/${keyId}/effective-model-deployments`,
    ));
  }

  getCustomKeyPermissions(keyId: number): Promise<CustomKeyPermissions> {
    return firstValueFrom(this.http.get<CustomKeyPermissions>(`/api/admin/api-keys/${keyId}/custom-permissions`));
  }

  setCustomKeyPermissions(keyId: number, permissions: CustomKeyPermissions): Promise<void> {
    return firstValueFrom(this.http.put<void>(`/api/admin/api-keys/${keyId}/custom-permissions`, permissions));
  }

  async createApiKey(
    teamId: number,
    payload: CreateApiKeyPayload,
  ): Promise<{ id: number; key_value: string; name: string; environment: string }> {
    const res = await firstValueFrom(
      this.http.post<{ id: number; api_key: string; name?: string; environment?: string }>(
        `/api/admin/teams/${teamId}/api-keys`,
        payload,
      ),
    );
    // The server names the key and its environment when the request left them empty.
    return {
      id: res.id,
      key_value: res.api_key,
      name: res.name ?? payload.name ?? '',
      environment: res.environment ?? payload.environment,
    };
  }

  /** Rotating another member's personal key returns no value: only its holder sees it. */
  rotateApiKey(keyId: number): Promise<{ result: string; api_key?: string }> {
    return firstValueFrom(
      this.http.post<{ result: string; api_key?: string }>(`/api/admin/api-keys/${keyId}/rotate`, {}),
    );
  }

  deleteApiKey(keyId: number): Promise<void> {
    return firstValueFrom(this.http.delete<void>(`/api/admin/api-keys/${keyId}`));
  }

  getMyTeams(): Promise<MyTeam[]> {
    return firstValueFrom(this.http.get<MyTeam[]>('/api/teams/mine'));
  }
}
