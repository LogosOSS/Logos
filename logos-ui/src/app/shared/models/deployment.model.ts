/** How a deployment plan stands. A plan runs until every step has ended. */
export type PlanStatus = 'running' | 'succeeded' | 'failed' | 'rolled_back';

/**
 * What Logos knows about the work of one deployer. `waiting`: the core has to end first. `ordered`: released, and the
 * deployer has not taken it yet. `cancelled`: it never started, because the core failed or the plan was abandoned.
 */
export type StepStatus =
  | 'waiting'
  | 'ordered'
  | 'running'
  | 'succeeded'
  | 'unchanged'
  | 'rolled_back'
  | 'failed'
  | 'cancelled';

export type KeyedDeployerKind = 'core' | 'agent_worker';
export type DeployerKind = KeyedDeployerKind | 'worker';

export interface StepBrief {
  name: string;
  kind: DeployerKind;
  status: StepStatus;
}

export interface DeploymentEvent {
  at: string;
  phase: string;
  note: string;
}

/** How the image download stands that a worker does while it waits for the core. */
export interface EarlyDownload {
  state: 'downloading' | 'downloaded' | 'failed';
  message?: string;
}

export interface StepDetails {
  drained_requests?: number;
  drain_seconds?: number;
  sole_replica_models?: string[];
  early_download?: EarlyDownload;
}

export interface DeploymentStep {
  id: string;
  position: number;
  kind: DeployerKind;
  deployer_name: string;
  native_mlx?: boolean;
  status: StepStatus;
  phase: string | null;
  failure: string | null;
  message: string | null;
  started_at: string | null;
  finished_at: string | null;
  last_activity_at: string;
  events: DeploymentEvent[];
  failure_logs: string | null;
  details: StepDetails;
}

export interface DeploymentPlan {
  id: string;
  /** The number of the deployment on its Logos, as the page shows it: #142. */
  number: number;
  tag: string;
  status: PlanStatus;
  initiator: string;
  reason: string | null;
  abandoned_by: string | null;
  created_at: string;
  finished_at: string | null;
  last_activity_at: string;
  /** One dot per deployer, for the history. */
  steps: StepBrief[];
  /** The full steps. Only the detail view of a plan has them. */
  step_details: DeploymentStep[] | null;
}

export interface Deployer {
  id: string;
  name: string;
  kind: DeployerKind;
  native_mlx?: boolean;
  /** Seen recently. The button to deploy is off while the core deployer is not online. */
  online: boolean;
  last_seen_at: string | null;
  version: string | null;
  created_at: string;
}

/** The answer to making a deployer or replacing its key. The key is shown once and cannot be read again. */
export interface DeployerCreated {
  deployer: Deployer;
  key: string;
}

export interface DeploymentOverview {
  /**
   * A protected Logos (Prod) shows a warning, and a dialog asks the admin to confirm before it starts a deployment.
   * False on a Logos that needs no confirmation (Dev and Test).
   */
  requires_confirmation: boolean;
  deployers: Deployer[];
  can_start: boolean;
  /** Why a deployment cannot start now, in a sentence. */
  blocked_reason: string | null;
}

/** A published build: of main, or on Dev and Test also of an open pull request. */
export interface Build {
  /** What a deployment of this build uses. */
  tag: string;
  /** The full commit hash. */
  sha: string;
  title: string;
  committed_at: string;
  /** Null for a build of main. */
  pull_request: number | null;
}

export interface BuildList {
  /** The newest commit first. */
  builds: Build[];
  /** Why the list may be old or empty, in a sentence. Null if it is current. */
  error: string | null;
}

/** What a deployment of a tag would do. */
export interface TagCheck {
  /** The tag that the deployment uses: for a moving tag on Dev and Test, the tag of its newest build. */
  tag: string;
  /** Why this Logos refuses the tag, or null. */
  refusal: string | null;
  warnings: string[];
}

const COMMIT_TAG = /^(pr-\d+-)?([0-9a-f]{40})$/;

/** The tag as the page shows it: a commit hash is cut to its first 7 characters. */
export function shortTag(tag: string): string {
  const match = COMMIT_TAG.exec(tag);
  return match ? `${match[1] ?? ''}${match[2].slice(0, 7)}` : tag;
}

export const PLAN_STATUS_LABEL: Record<PlanStatus, string> = {
  running: 'Running',
  succeeded: 'Succeeded',
  failed: 'Failed',
  rolled_back: 'Rolled back',
};

export const STEP_STATUS_LABEL: Record<StepStatus, string> = {
  waiting: 'Waiting for the core',
  ordered: 'Waiting for the deployer',
  running: 'Running',
  succeeded: 'Succeeded',
  unchanged: 'Unchanged',
  rolled_back: 'Rolled back',
  failed: 'Failed',
  cancelled: 'Not started',
};

/** The tone of a status in the page: one colour for each of the four plan states, grey for what did not run. */
export type StatusTone = 'running' | 'succeeded' | 'failed' | 'rolled-back' | 'idle';

export function stepTone(status: StepStatus): StatusTone {
  switch (status) {
    case 'running':
      return 'running';
    case 'succeeded':
    case 'unchanged':
      return 'succeeded';
    case 'failed':
      return 'failed';
    case 'rolled_back':
      return 'rolled-back';
    default:
      return 'idle';
  }
}

export function planTone(status: PlanStatus): StatusTone {
  return status === 'rolled_back' ? 'rolled-back' : status;
}

// ── What the page draws from a step ───────────────────────────────────────

/** The four segments of the phase bar. The drain passes at once on a core host, and the segment stays done. */
export const PHASE_NAMES = ['Pull', 'Drain', 'Swap', 'Verify'] as const;

export type PhaseState = 'done' | 'active' | 'pending' | 'failed' | 'rolled_back';

const PHASE_INDEX: Record<string, number> = {
  queued: 0,
  pulling: 0,
  draining: 1,
  swapping: 2,
  verifying: 3,
  rolling_back: 3,
};

/** The segment in which a failure happened, by the kind of failure that the deployer reports. */
const FAILURE_INDEX: Record<string, number> = {
  pull_failed: 0,
  drain_failed: 1,
  drain_timeout: 1,
  drain_blocked: 1,
  drain_unknown: 1,
  swap_failed: 2,
  verify_failed: 3,
  rollback_failed: 3,
};

type PhaseInput = Pick<DeploymentStep, 'status' | 'phase' | 'failure'> &
  Partial<Pick<DeploymentStep, 'details'>>;

/** The state of each segment of the phase bar for a step. */
export function phaseStates(step: PhaseInput): PhaseState[] {
  const at = (phase: string | null) => PHASE_INDEX[phase ?? ''] ?? 0;
  const upTo = (index: number, state: PhaseState): PhaseState[] =>
    PHASE_NAMES.map((_, i) => (i < index ? 'done' : i === index ? state : 'pending'));
  switch (step.status) {
    case 'succeeded':
    case 'unchanged':
      return PHASE_NAMES.map(() => 'done');
    case 'running':
      return step.phase === 'rolling_back' ? upTo(3, 'rolled_back') : upTo(at(step.phase), 'active');
    case 'failed':
      return upTo(FAILURE_INDEX[step.failure ?? ''] ?? at(step.phase), 'failed');
    case 'rolled_back':
      return upTo(FAILURE_INDEX[step.failure ?? ''] ?? 3, 'failed');
    case 'waiting':
    case 'ordered':
      // A worker can download its image before it starts. That fills the first segment early.
      switch (step.details?.early_download?.state) {
        case 'downloading':
          return upTo(0, 'active');
        case 'downloaded':
          return upTo(0, 'done');
        default:
          return PHASE_NAMES.map(() => 'pending');
      }
    default:
      return PHASE_NAMES.map(() => 'pending');
  }
}

/** The kind of a node as the page says it. */
export function nodeKindLabel(kind: DeployerKind, nativeMlx = false): string {
  if (kind === 'worker' && nativeMlx) return 'MLX worker';
  return { core: 'Core node', worker: 'GPU worker', agent_worker: 'Agent worker' }[kind];
}

/** What each kind of failure says, as a phrase for a status line. Logos sets `timed_out` itself, for a silent deployer. */
const FAILURE_LABEL: Record<string, string> = {
  pull_failed: 'Image pull failed',
  drain_failed: 'Drain failed',
  drain_timeout: 'Drain timed out',
  drain_blocked: 'Drain blocked',
  drain_unknown: 'Drain state unknown',
  swap_failed: 'Swap failed',
  verify_failed: 'Verification failed',
  rollback_failed: 'Rollback failed',
  internal_error: 'Internal error',
  timed_out: 'Timed out',
};

/** A kind of failure as a short phrase. A kind that this page does not know reads as its code in words. */
export function failureLabel(failure: string): string {
  // A deployer reports the kind as free text, so any word may arrive: only a label of our own counts.
  if (Object.hasOwn(FAILURE_LABEL, failure)) return FAILURE_LABEL[failure];
  const words = failure.replace(/_/g, ' ').trim();
  return words ? words.charAt(0).toUpperCase() + words.slice(1) : failure;
}

/** The first line of a text, for a status line that must stay short. */
export function firstLine(text: string | null | undefined): string {
  return (text ?? '').trim().split('\n')[0].trim();
}

const DRAIN_NOTE = /^waiting for the node to drain: (\d+) request\(s\)/i;

/** What the second line of a status says about an early download. */
const EARLY_DOWNLOAD_LINE: Record<EarlyDownload['state'], string> = {
  downloading: 'downloading the image',
  downloaded: 'image downloaded',
  failed: 'early download failed',
};

/**
 * What a node is doing, in a few words: the status line of a node row. While a node drains, the line is cut to the
 * number of requests that are left, on a second line. The page of the deployment has the full message in its events.
 * How an early download stands is a second line too, never part of the first one.
 */
export function stepStatusText(step: DeploymentStep, tag: string): string {
  switch (step.status) {
    case 'running': {
      const note = firstLine(step.events[step.events.length - 1]?.note);
      const drain = DRAIN_NOTE.exec(note);
      if (drain) return `Waiting for the node to drain:\n${drain[1]} request(s)`;
      if (note) return note;
      // A node that took its order, and has nothing to tell yet, may still download early.
      return step.details?.early_download?.state === 'downloading'
        ? `${STEP_STATUS_LABEL.running}\n${EARLY_DOWNLOAD_LINE.downloading}`
        : STEP_STATUS_LABEL.running;
    }
    case 'succeeded':
      return `Done, runs ${shortTag(tag)}`;
    case 'unchanged':
      return `Unchanged, already runs ${shortTag(tag)}`;
    case 'failed':
    case 'rolled_back':
      return firstLine(step.message) || STEP_STATUS_LABEL[step.status];
    case 'waiting':
    case 'ordered':
      return waitingText(step);
    default:
      return STEP_STATUS_LABEL[step.status];
  }
}

/** What a node says while it waits, with how its early download stands. */
function waitingText(step: DeploymentStep): string {
  if (step.native_mlx) return step.status === 'waiting' ? 'Waiting for the core' : 'Waiting for the Mac to start the update';
  const label = STEP_STATUS_LABEL[step.status];
  const state = step.details?.early_download?.state;
  return state ? `${label}\n${EARLY_DOWNLOAD_LINE[state]}` : label;
}

/**
 * Why the early download of a node that still waits failed, for the warning on that node. The status line only says
 * that it failed. Null if there is nothing to warn about.
 */
export function earlyDownloadProblem(step: DeploymentStep): string | null {
  const download = step.details?.early_download;
  const waits = step.status === 'waiting' || step.status === 'ordered';
  if (!waits || download?.state !== 'failed') return null;
  return firstLine(download.message) || 'No reason given.';
}

/** "Oct 31, 2026, 1:58:00 PM": the full time for the title of a relative time. */
export function fullDate(iso: string | null | undefined): string {
  if (!iso) return '';
  const date = new Date(iso);
  return Number.isNaN(date.getTime())
    ? ''
    : date.toLocaleString('en-US', {
        month: 'short',
        day: 'numeric',
        year: 'numeric',
        hour: 'numeric',
        minute: '2-digit',
        second: '2-digit',
      });
}

/** "13:41:07" in the local time, for the timeline of a node. */
export function clockTime(iso: string): string {
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? '' : date.toLocaleTimeString('en-GB');
}

/** The title of an event in the timeline of a node. */
export function eventTitle(phase: string, status: StepStatus, nativeMlx = false): string {
  switch (phase) {
    case 'queued':
      return 'Queued';
    case 'pulling':
      return 'Pull';
    case 'draining':
      return 'Drain';
    case 'swapping':
      return nativeMlx ? 'Install' : 'Swap';
    case 'verifying':
      return 'Verify';
    case 'rolling_back':
      return 'Rolling back';
    case 'done':
      return STEP_STATUS_LABEL[status];
    default:
      return phase;
  }
}
