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

/** Whether a save changed a setting that other nodes take. A change of TP, KV cache or context length never does. */
export function sharedSettingsChanged(before: NodeConfigEntry | undefined, after: NodeConfigEntry | undefined): boolean {
  if (!after) return false;
  const left = JSON.stringify([sharedPart(before?.capability ?? {}), sharedPart(before?.overrides ?? {})], (_, v) =>
    v && typeof v === 'object' && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).sort()) : v,
  );
  const right = JSON.stringify([sharedPart(after.capability), sharedPart(after.overrides)], (_, v) =>
    v && typeof v === 'object' && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).sort()) : v,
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

  ngOnChanges(changes: SimpleChanges): void {
    if (this.visible && (changes['visible'] || changes['model'] || changes['providerId'])) {
      void this.load();
    }
  }

  async load(): Promise<void> {
    this.loading.set(true);
    this.failure.set(null);
    try {
      this.shares.set(await this.service.getNodeShares(this.providerId, this.model));
    } catch {
      this.shares.set(null);
      this.failure.set('The list of nodes could not be loaded.');
    } finally {
      this.loading.set(false);
    }
  }

  async add(node: NodeShareNode): Promise<void> {
    this.busy.set(node.provider_id);
    this.failure.set(null);
    try {
      const { results } = await this.service.addNodeShares(this.providerId, this.model, [node.provider_id]);
      const error = results.find((r) => !r.ok)?.error;
      if (error) {
        this.failure.set(error);
      }
    } catch {
      this.failure.set('The configuration could not be shared with this node.');
    }
    await this.reload();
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
   * The node leaves the sharing first, so that the automatic sharing does not give it the configuration again.
   */
  async remove(node: NodeShareNode): Promise<void> {
    this.removeAsk.set(null);
    this.busy.set(node.provider_id);
    this.failure.set(null);
    try {
      await this.service.removeNodeShare(this.providerId, this.model, node.provider_id);
    } catch {
      this.failure.set('The node could not be removed.');
      await this.reload();
      return;
    }
    if (node.state === 'shared') {
      try {
        const cfg = await this.service.getNodeConfig(node.provider_id);
        await this.service.replaceNodeConfig(
          node.provider_id,
          cfg.revision,
          cfg.entries.filter((entry) => entry.model_name !== this.model),
        );
      } catch {
        this.failure.set(`The model could not be disconnected from ${node.name}. The node is out of the sharing, and the model stays connected.`);
      }
    }
    await this.reload();
  }

  private async reload(): Promise<void> {
    try {
      this.shares.set(await this.service.getNodeShares(this.providerId, this.model));
    } catch {
      this.failure.set(this.failure() ?? 'The list of nodes could not be loaded.');
    } finally {
      this.busy.set(null);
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
