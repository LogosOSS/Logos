import { PLAN_STATUS_LABEL, PlanStatus, StatusTone, failureLabel, planTone } from './deployment.model';

export type AuditEventType = 'permission' | 'deployment';

/**
 * The `source` of an entry that this environment recorded itself. Any other source is the host name of another
 * environment, whose deployments this one keeps a copy of.
 */
export const LOCAL_SOURCE = 'local';

/**
 * Who did it. A change that Logos made itself (a cascade, a migration) has no user and the role `system`. A deployment
 * records no role. The user can be gone: then only the id is left, and the name if one was known. The copy of a
 * deployment of another environment has a name and no id: the id belongs to the database of that environment.
 */
export interface AuditActor {
  user_id: number | null;
  name: string | null;
  role: string | null;
}

/** A grant or revoke of a model, provider or alias. The names are the ones of the time of the change. */
export interface PermissionChange {
  id: number;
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

/**
 * Where the image of a deployment comes from, by its tag. `moving` is a tag such as `latest`, which names no fixed
 * build. `other` is a tag of no known form.
 */
export type BuildKind = 'main' | 'pull_request' | 'release' | 'moving' | 'other';

export interface DeploymentBuild {
  kind: BuildKind;
  /** The number of the pull request, for a build of a pull request whose tag names it. */
  pull_request: number | null;
}

/** A deployment, as it stands now. It is listed at the time that it started. */
export interface DeploymentRecord {
  id: string;
  number: number;
  tag: string;
  /** The full hash of the commit that the tag was built from, or null for a tag that names none (a release). */
  commit: string | null;
  build: DeploymentBuild;
  status: PlanStatus;
  /** The host name of the environment that ran it, as it was recorded, or null if none was recorded. */
  environment: string | null;
  /** The name that the settings of this environment give that environment, such as Dev, or null if they give none. */
  environment_name: string | null;
  /** The kind of failure that the deployer reported, if a step failed. */
  failure: string | null;
  /** The deployer that reported it. */
  failed_deployer: string | null;
  /** The first line of what that deployer said. */
  failure_message: string | null;
  /** The person who abandoned the plan, if one did. */
  abandoned_by: string | null;
  finished_at: string | null;
  /** The page of the deployment in the other environment, for a copy. A deployment of this environment has none. */
  link: string | null;
}

interface AuditEventBase {
  occurred_at: string;
  /** `local`, or the host name of the other environment that the entry was copied from. */
  source: string;
  actor: AuditActor;
}

export interface PermissionAuditEvent extends AuditEventBase {
  type: 'permission';
  permission: PermissionChange;
}

export interface DeploymentAuditEvent extends AuditEventBase {
  type: 'deployment';
  deployment: DeploymentRecord;
}

export type AuditEvent = PermissionAuditEvent | DeploymentAuditEvent;

/** One page of the log. `next_cursor` is what the next page asks for, or null on the last page. */
export interface AuditPage {
  events: AuditEvent[];
  next_cursor: string | null;
}

/** The team, key, model and provider filters name permissions, so they leave out the deployments. */
export interface AuditFilters {
  type?: AuditEventType;
  team_id?: number;
  api_key_id?: number;
  model_id?: number;
  provider_id?: number;
  /** `local` for what happened in this environment, or the host name of another one for the copy of its deployments. */
  source?: string;
  from?: string;
  to?: string;
}

/** Another environment that this one keeps a copy of, and how the last read of it went. */
export interface PeerSource {
  /** The host name of the other environment. It is also the `source` of its entries. */
  id: string;
  /** The name that the settings give it, such as Dev, or null if they give none or no longer name it. */
  name: string | null;
  /** False if the settings no longer name it: its copies stay in the log. */
  configured: boolean;
  last_attempt_at: string | null;
  /** When a read last ended without an error. */
  last_success_at: string | null;
  /** Why the last read failed, or null if it did not. */
  last_error: string | null;
}

export interface AuditSources {
  /** The name of this environment, such as Prod, or null if the settings give none. */
  name: string | null;
  peers: PeerSource[];
}

/**
 * The label of the pill of a deployment. The log records outcomes, so a deployment that has not ended has none yet: it
 * gets a neutral pill instead of the "Running" of the Deployments page.
 */
export const AUDIT_OUTCOME_LABEL: Record<PlanStatus, string> = { ...PLAN_STATUS_LABEL, running: 'No outcome yet' };

/** The colour of that pill: grey without an outcome, else the colour of the Deployments page. */
export function auditOutcomeTone(status: PlanStatus): StatusTone {
  return status === 'running' ? 'idle' : planTone(status);
}

/** Where the image of a deployment comes from, as a short label. A tag of no known form has none. */
export function buildLabel(build: DeploymentBuild): string | null {
  switch (build.kind) {
    case 'main':
      return 'Main';
    case 'pull_request':
      return build.pull_request === null ? 'Pull request' : `PR #${build.pull_request}`;
    case 'release':
      return 'Release';
    case 'moving':
      return 'Moving tag';
    default:
      return null;
  }
}

/** The line that says what failed and where: "Image pull failed · Core host". Null if no step failed. */
export function outcomeLine(run: Pick<DeploymentRecord, 'failure' | 'failed_deployer'>): string | null {
  if (!run.failure) return null;
  const label = failureLabel(run.failure);
  return run.failed_deployer ? `${label} · ${run.failed_deployer}` : label;
}
