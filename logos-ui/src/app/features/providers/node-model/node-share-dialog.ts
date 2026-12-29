import { ChangeDetectionStrategy, Component, EventEmitter, Input, OnChanges, Output, SimpleChanges, inject, signal } from '@angular/core';
import { ProviderManagementService } from '../../../core/services/provider-management.service';
import { DataTableComponent } from '../../../shared/components/data-table/data-table';
import { ErrorMessageComponent } from '../../../shared/components/error-message/error-message';
import { ModalConfirmComponent } from '../../../shared/components/modal/modal-confirm/modal-confirm';
import { ModalFormComponent } from '../../../shared/components/modal/modal-form/modal-form';
import { NodeConfigEntry, NodeShareNode, NodeShares } from '../../../shared/models/node-config.model';

/**
 * Settings that a node never takes from another node. It finds TP, KV cache and context length in its own
 * calibration. The pipeline size and the GPU choice belong to the hardware of the source node.
 */
export const NOT_SHARED_KEYS = ['tensor_parallel_size', 'kv_cache_memory_bytes', 'max_model_len', 'pipeline_parallel_size', 'gpu_devices'];

const REMOTE_CODE_FLAGS = ['--trust-remote-code', '--code-revision'];

function sharedPart(values: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(values)) {
    if (NOT_SHARED_KEYS.includes(key)) continue;
    out[key] = key === 'extra_args' && Array.isArray(value) ? value.filter((arg) => !REMOTE_CODE_FLAGS.includes(String(arg).split('=', 1)[0])) : value;
  }
  return out;
}

/** Orders the entries of an object by key, so that two equal objects give the same text. */
const byKey = ([a]: [string, unknown], [b]: [string, unknown]): number => (a < b ? -1 : a > b ? 1 : 0);

/** Whether a save changed a setting that other nodes take. A change of TP, KV cache or context length never does. */
export function sharedSettingsChanged(before: NodeConfigEntry | undefined, after: NodeConfigEntry | undefined): boolean {
  if (!after) return false;
  const left = JSON.stringify([sharedPart(before?.capability ?? {}), sharedPart(before?.overrides ?? {})], (_, v) =>
    v && typeof v === 'object' && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).sort(byKey)) : v,
  );
  const right = JSON.stringify([sharedPart(after.capability), sharedPart(after.overrides)], (_, v) =>
    v && typeof v === 'object' && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).sort(byKey)) : v,
  );
  return left !== right;
}

/** The label of the state of a node in the list. A node that refused the configuration shows Failed. */
export function shareStateLabel(node: NodeShareNode): string {
  if (node.state === 'shared') return 'Shared';
  return node.state === 'excluded' && node.last_error ? 'Failed' : 'Not shared';
}

/** The colour of the status dot of a node in the list. */
export function shareTone(node: NodeShareNode): 'ok' | 'gray' | 'err' {
  if (node.state === 'shared') return 'ok';
  return node.state === 'excluded' && node.last_error ? 'err' : 'gray';
}

/** The colour of the calibration status of a node that took the configuration. */
export function calibrationTone(node: NodeShareNode): 'ok' | 'gray' | 'warn' {
  return node.calibration === 'calibrated' ? 'ok' : node.calibration === 'outdated' ? 'warn' : 'gray';
}

/** The calibration of the model on a node that took the configuration, or null for another node. */
export function shareCalibrationLabel(node: NodeShareNode): string | null {
  if (node.state !== 'shared') return null;
  return node.calibration === 'calibrated' ? 'Calibrated' : node.calibration === 'outdated' ? 'Calibration outdated' : 'Not calibrated';
}

/** The note under the name of a node that is not shared, or null. It says why, or what Logos does next. */
export function shareWarning(node: NodeShareNode): string | null {
  switch (node.state) {
    case 'shared':
      return null;
    case 'excluded':
      return node.last_error ? `The worker rejected the config. ${node.last_error}` : 'The node was removed from the sharing.';
    case 'pending':
      return node.online ? 'Logos shares the configuration with this node.' : 'Shared automatically when the node comes online.';
    default:
      if (node.has_own_config) return 'This node has its own configuration.';
      if (node.reserved) return 'The worker is reserved.';
      return node.status === 'too_few_gpus' ? node.reason : null;
  }
}

/**
 * Lists the nodes of the same platform that share the configuration of a model with this node. An admin adds
 * and removes nodes. TP, KV cache and context length are never shared: each node finds them in its own calibration.
 */
@Component({
  selector: 'app-node-share-dialog',
  standalone: true,
  imports: [DataTableComponent, ModalConfirmComponent, ModalFormComponent, ErrorMessageComponent],
  templateUrl: './node-share-dialog.html',
  styleUrl: './node-share-dialog.scss',
  changeDetection: ChangeDetectionStrategy.Eager,
})
export class NodeShareDialogComponent implements OnChanges {
  private readonly service = inject(ProviderManagementService);

  @Input({ required: true }) visible = false;
  @Input({ required: true }) providerId!: number;
  @Input({ required: true }) model!: string;
  @Output() visibleChange = new EventEmitter<boolean>();

  readonly shares = signal<NodeShares | null>(null);
  readonly loading = signal(false);
  readonly failure = signal<string | null>(null);
  /** The node that the admin is about to remove, so that the model is disconnected from it. */
  readonly removeAsk = signal<NodeShareNode | null>(null);
  /** The node whose change is on its way. */
  readonly busy = signal<number | null>(null);
  readonly label = shareStateLabel;
  readonly warning = shareWarning;
  readonly calibration = shareCalibrationLabel;
  readonly tone = shareTone;
  readonly calibrationTone = calibrationTone;

  /** The latest request for the list; an answer to an older one is dropped. */
  private loadToken = 0;

  ngOnChanges(changes: SimpleChanges): void {
    if (changes['model'] || changes['providerId']) {
      // The rows, the question about removing and the busy row belong to the node and model that were shown before.
      this.loadToken++;
      this.shares.set(null);
      this.removeAsk.set(null);
      this.busy.set(null);
      this.failure.set(null);
      this.loading.set(false);
    }
    if (this.visible && (changes['visible'] || changes['model'] || changes['providerId'])) {
      void this.load();
    }
  }

  /** Whether the dialog still shows the node and the model that an action started with. */
  private current(id: number, model: string): boolean {
    return id === this.providerId && model === this.model;
  }

  async load(): Promise<void> {
    const token = ++this.loadToken;
    this.loading.set(true);
    this.failure.set(null);
    try {
      const list = await this.service.getNodeShares(this.providerId, this.model);
      if (token === this.loadToken) this.shares.set(list);
    } catch {
      if (token === this.loadToken) {
        this.shares.set(null);
        this.failure.set('The list of nodes could not be loaded.');
      }
    } finally {
      if (token === this.loadToken) this.loading.set(false);
    }
  }

  async add(node: NodeShareNode): Promise<void> {
    const id = this.providerId;
    const model = this.model;
    this.busy.set(node.provider_id);
    this.failure.set(null);
    try {
      const { results } = await this.service.addNodeShares(id, model, [node.provider_id]);
      const error = results.find((r) => !r.ok)?.error;
      if (error && this.current(id, model)) {
        this.failure.set(error);
      }
    } catch {
      if (this.current(id, model)) {
        this.failure.set('The configuration could not be shared with this node.');
      }
    }
    await this.reload(id, model);
  }

  /** A node that took the configuration has it stored, so removing it asks first. A node that waits has nothing to delete. */
  askToRemove(node: NodeShareNode): void {
    if (node.state === 'shared') {
      this.removeAsk.set(node);
    } else {
      void this.remove(node);
    }
  }

  confirmRemove(): Promise<void> {
    const node = this.removeAsk();
    return node ? this.remove(node) : Promise.resolve();
  }

  /**
   * Takes a node out of the sharing and disconnects the model from it: the stored configuration of the model on the node is deleted.
   * The application server does both in one request, so either both happen or the node stays as it was. The server decides from the
   * current state whether there is a configuration to delete, because a row that waited can have taken the configuration since.
   */
  async remove(node: NodeShareNode): Promise<void> {
    const id = this.providerId;
    const model = this.model;
    this.removeAsk.set(null);
    this.busy.set(node.provider_id);
    this.failure.set(null);
    try {
      await this.service.removeNodeShare(id, model, node.provider_id, true);
    } catch (e) {
      if (this.current(id, model)) {
        const text = (e as { error?: { error?: string; detail?: string } })?.error;
        this.failure.set(text?.error ?? text?.detail ?? 'The node could not be removed.');
      }
    }
    await this.reload(id, model);
  }

  /** Reads the list again after a change. If the dialog moved to another node or model meanwhile, the answer is not for it. */
  private async reload(id: number, model: string): Promise<void> {
    if (!this.current(id, model)) return;
    const token = ++this.loadToken;
    try {
      const list = await this.service.getNodeShares(id, model);
      if (token === this.loadToken) this.shares.set(list);
    } catch {
      if (token === this.loadToken) this.failure.set(this.failure() ?? 'The list of nodes could not be loaded.');
    } finally {
      if (this.current(id, model)) this.busy.set(null);
    }
  }

  canAdd(node: NodeShareNode): boolean {
    return (node.state === 'available' || node.state === 'excluded') && node.online;
  }

  canRemove(node: NodeShareNode): boolean {
    return node.state === 'shared' || node.state === 'pending';
  }

  /** Deleting the configuration of a node needs its worker. */
  canRemoveNow(node: NodeShareNode): boolean {
    return node.state !== 'shared' || node.online;
  }
}
