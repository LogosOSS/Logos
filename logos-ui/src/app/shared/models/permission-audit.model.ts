export interface PermissionAuditEntry {
  id: number;
  occurred_at: string;
  actor_user_id: number | null;
  actor_role: string;
  team_id: number | null;
  team_name: string | null;
  api_key_id: number | null;
  scope_type: 'team' | 'api_key';
  scope_id: number;
  scope_name: string | null;
  /** An alias grant gives the model that carries the alias; `target_name` is the alias. */
  target_type: 'model' | 'provider' | 'alias';
  target_id: number;
  target_name: string | null;
  action: 'grant' | 'revoke';
  cause: 'direct' | 'cascade' | 'migration' | 'repair';
}

export interface PermissionAuditFilters {
  team_id?: number;
  api_key_id?: number;
  model_id?: number;
  provider_id?: number;
  from?: string;
  to?: string;
}

/** One acceptance of a requested model's license agreement. */
export interface LicenseApproval {
  scope: 'global' | 'team';
  team_id: number | null;
  team_name: string | null;
  user_id: number | null;
  username: string | null;
  approved_at: string | null;
}

/** A requested model's license agreement and its acceptances, for the audit log. */
export interface LicenseAcceptanceRow {
  requested_model_id: number;
  model_name: string;
  is_gated: boolean | null;
  license_id: string | null;
  license_text: string | null;
  use_policy_file: string | null;
  use_policy_text: string | null;
  license_fetched_date: string | null;
  approvals: LicenseApproval[];
}
