export const TEAM_PRIVACY = {
  LOCAL: 'Local models only',
  EU: 'Local models and cloud processing in the EU',
  WORLDWIDE: 'Local models and cloud processing worldwide',
} as const;

export type TeamPrivacy = keyof typeof TEAM_PRIVACY;

/** The short name of a privacy scope, for a card or a badge. */
export const TEAM_PRIVACY_SHORT: Record<TeamPrivacy, string> = {
  LOCAL: 'Local',
  EU: 'EU',
  WORLDWIDE: 'Worldwide',
};

/** One line for a card: what a team may reach under a privacy scope. */
export const TEAM_PRIVACY_BRIEF: Record<TeamPrivacy, string> = {
  LOCAL: 'Own GPU workers only',
  EU: 'Own workers, EU cloud',
  WORLDWIDE: 'Any cloud, third-party hardware',
};

/** The same in a full sentence, for a hint. Each scope includes the ones before it. */
export const TEAM_PRIVACY_DETAIL: Record<TeamPrivacy, string> = {
  LOCAL: 'Requests run on our own GPU workers only.',
  EU: 'Requests run on our own GPU workers and on cloud providers in the EU.',
  WORLDWIDE: 'Requests run on our own GPU workers, on cloud providers worldwide and on third-party hardware.',
};

export const TEAM_PRIVACY_OPTIONS = Object.entries(TEAM_PRIVACY);

export interface Team {
  id: number;
  name: string;
  owners: { id: number; username: string; prename: string; name: string }[];
  member_count: number;
  model_count: number;
  default_cloud_rpm_limit: number | null;
  default_cloud_tpm_limit: number | null;
  default_local_rpm_limit: number | null;
  default_local_tpm_limit: number | null;
  /** Queue priority of the team's traffic (1..10); null = not set. */
  priority: number | null;
  is_caller_owner: boolean;
  privacy_scope: TeamPrivacy;
  /** Compatibility field for older clients. */
  managed: boolean;
  /** Compatibility field for older clients. */
  keycloak_group: string | null;
}

export interface AdminUser {
  id: number;
  username: string;
  prename: string;
  name: string;
}

export interface TeamDetail {
  id: number;
  name: string;
  is_caller_owner: boolean;
  privacy_scope: TeamPrivacy;
  team_monthly_budget_micro_cents: number | null;
  budget_used_micro_cents: number | null;
  default_monthly_budget_micro_cents: number | null;
  default_cloud_rpm_limit: number | null;
  default_cloud_tpm_limit: number | null;
  default_local_rpm_limit: number | null;
  default_local_tpm_limit: number | null;
  /** Queue priority of the team's traffic (1..10); null = not set. */
  priority: number | null;
  /** Compatibility field for older clients. */
  managed: boolean;
  /** Compatibility field for older clients. */
  keycloak_group: string | null;
  /** When true, this team's name and traffic appear on the public stats page. */
  show_on_public_stats: boolean;
  /** Free-text group the public stats page sorts this team into; null = uncategorized. */
  public_category: string | null;
}

export interface TeamMember {
  id: number;
  username: string;
  prename: string;
  name: string;
  email: string;
  is_owner: boolean;
  developer_monthly_budget_micro_cents: number | null;
  /** Compatibility field for older clients. */
  managed: boolean;
}

export interface TeamApiKey {
  id: number;
  name: string;
  user_id?: number;
  key_value?: string;
  key_type?: string;
  environment?: string;
  environment_type?: string | null;
  log?: 'BILLING' | 'FULL';
  use_custom_permissions?: boolean;
  used_micro_cents?: number;
  settings?: {
    budget_limit_micro_cents?: number | null;
    cloud_rpm_limit?: number | null;
    cloud_tpm_limit?: number | null;
    local_rpm_limit?: number | null;
    local_tpm_limit?: number | null;
  };
  monthly_budget_micro_cents: number | null;
  cloud_rpm_limit: number | null;
  cloud_tpm_limit: number | null;
  local_rpm_limit: number | null;
  local_tpm_limit: number | null;
}

export interface ApiKeyUpdatePayload {
  environment?: string;
  environment_type?: string;
  log?: 'BILLING' | 'FULL';
  use_custom_permissions?: boolean;
  budget_limit_micro_cents?: number | null;
  cloud_rpm_limit?: number | null;
  cloud_tpm_limit?: number | null;
  local_rpm_limit?: number | null;
  local_tpm_limit?: number | null;
}

export interface CreateApiKeyPayload {
  name?: string;
  key_type: 'application';
  environment: string;
  environment_type: string;
  log: 'BILLING';
  settings: {
    budget_limit_micro_cents: number | null;
    cloud_rpm_limit: number | null;
    cloud_tpm_limit: number | null;
    local_rpm_limit: number | null;
    local_tpm_limit: number | null;
  };
}

export interface ProviderItem {
  id: number;
  name: string;
  base_url?: string;
  provider_type?: 'logosnode' | 'cloud';
  reserved?: boolean;
  privacy_level?: string;
  cloud_provider_type?: string | null;
}

export interface ProviderModelItem {
  model_id: number;
  model_name: string;
}

export interface TeamModelPermission {
  id: number;
  model_id: number;
  model_name: string;
  provider_name: string;
}

export interface TeamLimitsPayload {
  team_monthly_budget_micro_cents?: number | null;
  default_monthly_budget_micro_cents?: number | null;
  default_cloud_rpm_limit?: number | null;
  default_cloud_tpm_limit?: number | null;
  default_local_rpm_limit?: number | null;
  default_local_tpm_limit?: number | null;
  show_on_public_stats?: boolean;
  /** Blank clears the category. */
  public_category?: string;
}

/** Per-provider monthly budget override (null = unlimited / sponsored). */
export interface TeamProviderBudget {
  provider_id: number;
  provider_name: string;
  provider_type?: string;
  monthly_budget_micro_cents: number | null;
}

/** GitHub repository linked to a team for later AI-workflow / SLO analysis. */
export interface RepositoryAgentSettings {
  automatic_workflow_analysis?: boolean;
  agent_enabled?: boolean;
  agent_instructions?: string | null;
  verification_command?: string | null;
  /** HTTPS hosts agent sessions may reach; empty means no internet. Logos admins only. */
  agent_egress_hosts?: string[];
  /** Whether agent sessions may reach any public HTTPS host instead of only the listed ones. Logos admins only. */
  agent_egress_unrestricted?: boolean;
  /** Whether the agent may comment on issues and pull requests during a session. Logos admins only. */
  agent_may_comment?: boolean;
}

export interface TeamRepository extends RepositoryAgentSettings {
  id: number;
  team_id: number;
  repo_url: string;
  repo_slug: string;
  branch: string;
  paths: string[] | null;
  created_at?: string;
  updated_at?: string;
  /** True when a non-revoked deploy key (or similar) is stored for this link. */
  has_credentials?: boolean;
  /** Latest succeeded analysis summary, if any. */
  latest_analysis?: WorkflowAnalysisSummary | null;
}

export interface TeamRepositoryPayload extends RepositoryAgentSettings {
  repo_url: string;
  branch?: string;
  paths?: string[] | null;
}

export interface WorkflowAnalysisSummary {
  id: number;
  status: string;
  source?: string;
  commit_sha?: string | null;
  finished_at?: string | null;
}

/** One LLM-calling step of a workflow, addressed by its tag. */
export interface AiWorkflowStep {
  id: number;
  name: string;
  sort_order: number;
  tag: string | null;
  /** Mermaid node id of the step in the diagram of its workflow; absent on steps of older analyses. */
  node_id?: string | null;
  recommended_slo?: RecommendedSlo | null;
  confirmed_slo?: RecommendedSlo | null;
}

export interface AiWorkflow {
  id: number;
  analysis_id: number;
  name: string;
  trigger_summary?: string | null;
  diagram_mermaid: string;
  sort_order: number;
  /** The owner saved diagram_mermaid; re-analyses keep it. */
  diagram_set_by_owner?: boolean;
  /** Agent Mermaid that differs from the owner's; Accept / Keep mine. */
  proposed_diagram_mermaid?: string | null;
  steps?: AiWorkflowStep[];
}

export type RecommendedSlo = 'ux-critical' | 'ux-high-prio' | 'ux-background';

export type RecommendationReviewStatus = 'pending' | 'accepted' | 'overridden';

/** Ordered optimization goals for a call site (most important first). */
export type ObjectiveKey = 'latency' | 'quality' | 'price';

export interface AiLlmCallRecommendation {
  id: number;
  analysis_id: number;
  workflow_id?: number | null;
  step_id?: number | null;
  team_id: number;
  file_path: string;
  start_line?: number | null;
  end_line?: number | null;
  code_url?: string | null;
  detected_model?: string | null;
  api_key_id?: number | null;
  recommended_slo: RecommendedSlo;
  /** Ranking of latency / quality / price (most important first). */
  objective_priority?: ObjectiveKey[];
  confidence: number;
  justification: string;
  traffic_flags?: Record<string, unknown> | null;
  review_status: RecommendationReviewStatus;
  confirmed_slo?: RecommendedSlo | null;
  confirmed_objective_priority?: ObjectiveKey[] | null;
  reviewed_by?: number | null;
  reviewed_at?: string | null;
  /** The owner picked detected_model; re-analyses keep it. */
  model_set_by_owner?: boolean;
  /** The review was carried over from an earlier decision by a re-analysis. */
  review_carried_over?: boolean;
  /** The owner's decision on the recommendation this one succeeds, when there was one. */
  previous?: PreviousDecision | null;
}

/** What was decided on a call site before the latest analysis proposed it again. */
export interface PreviousDecision {
  id: number;
  review_status: Exclude<RecommendationReviewStatus, 'pending'>;
  slo: RecommendedSlo;
  objective_priority: ObjectiveKey[];
  reviewed_at?: string | null;
}

/** Result of queueing an analysis of every linked repository. */
export interface AnalyzeAllResult {
  queued: number;
  already_in_flight: number;
  message: string;
}

export interface TeamWorkflowsResponse {
  team_id: number;
  repositories: {
    id: number;
    repo_slug: string;
    repo_url: string;
    branch: string;
    latest_analysis: WorkflowAnalysisSummary | null;
    workflows: AiWorkflow[];
    recommendations: AiLlmCallRecommendation[];
  }[];
  pending_recommendations: AiLlmCallRecommendation[];
}

export interface ReviewRecommendationPayload {
  action: 'accept' | 'override';
  confirmed_slo?: RecommendedSlo;
  confirmed_objective_priority?: ObjectiveKey[];
  api_key_id?: number;
  /** "No key": bind and re-prioritise no key, not even the one linked before. */
  no_api_key?: boolean;
}

export interface StoreDeployKeyPayload {
  private_key_pem: string;
  public_key_fingerprint?: string;
}

export interface MyTeam {
  id: number;
  name: string;
  is_caller_owner: boolean;
  privacy_scope: TeamPrivacy;
  team_monthly_budget_micro_cents: number | null;
  budget_used_micro_cents: number;
  member_count: number;
  owners: { id: number; prename: string; name: string }[];
}

export interface EffectiveModelDeployment {
  model_id: number;
  model_name: string;
  provider_id: number;
  provider_name: string;
  provider_type: string;
}
