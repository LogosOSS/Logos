import { PlanStatus, failureLabel } from './deployment.model';

export type AuditEventType = 'permission' | 'deployment';

/**
 * The `source` of an entry that this Logos recorded itself. Any other source is the name that this Logos gives another
 * Logos, whose deployments it keeps a copy of.
 */
export const LOCAL_SOURCE = 'local';

/**
 * Who did it. A change that Logos made itself (a cascade, a migration) has no user and the role `system`. A deployment
 * records no role. The user can be gone: then only the id is left, and the name if one was known. The copy of a
 * deployment of another Logos has a name and no id: the id belongs to the database of that Logos.
 */
export interface AuditActor {
  user_id: number | null;
  name: string | null;
  role: string | null;
}

/** A grant or revoke of a model or provider. The names are the ones of the time of the change. */
export interface PermissionChange {
  id: number;
  team_id: number | null;
  team_name: string | null;
  api_key_id: number | null;
  scope_type: 'team' | 'api_key';
  scope_id: number;
  scope_name: string | null;
  target_type: 'model' | 'provider';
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
  /** The host name of the Logos that ran it, or null if none was recorded. */
  environment: string | null;
  /** The kind of failure that the deployer reported, if a step failed. */
  failure: string | null;
  /** The deployer that reported it. */
  failed_deployer: string | null;
  /** The first line of what that deployer said. */
  failure_message: string | null;
  /** The admin who abandoned the plan, if one did. */
  abandoned_by: string | null;
  finished_at: string | null;
  /** The page of the deployment on the other Logos, for a copy. A deployment of this Logos has none. */
  link: string | null;
}

interface AuditEventBase {
  occurred_at: string;
  /** `local`, or the name of the other Logos that the entry was copied from. */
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
  /** `local` for what happened in this Logos, or the name of another Logos for the copy of its deployments. */
  source?: string;
  from?: string;
  to?: string;
}

/** Another Logos that this one keeps a copy of, and how the last read of it went. */
export interface PeerSource {
  /** The name of the other Logos in the log. It is also the `source` of its entries. */
  id: string;
  /** False if the settings no longer name it: its copies stay in the log. */
  configured: boolean;
  last_attempt_at: string | null;
  /** When a read last ended without an error. */
  last_success_at: string | null;
  /** Why the last read failed, or null if it did not. */
  last_error: string | null;
}

export interface AuditSources {
  peers: PeerSource[];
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
