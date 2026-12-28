import { ChangeDetectionStrategy, Component, computed, DestroyRef, inject, input, OnInit, signal } from '@angular/core';
import { RouterLink } from '@angular/router';

import { ModelManagementService } from '../../../core/services/model-management.service';

import { ProviderManagementService } from '../../../core/services/provider-management.service';
import { NodeInsights, NodeModelInsight } from '../../../shared/models/node-config.model';
import { DataTableComponent } from '../../../shared/components/data-table/data-table';
import { ModalConfirmComponent } from '../../../shared/components/modal/modal-confirm/modal-confirm';
import { ModalFormComponent } from '../../../shared/components/modal/modal-form/modal-form';
import { AppSelectOption } from '../../../shared/components/select/select';
import { SearchableSelectComponent } from '../../../shared/components/searchable-select/searchable-select';
import { loadFailure, saveFailure } from '../node-model/node-model-edit';
import { ErrorMessageComponent } from '../../../shared/components/error-message/error-message';
import { describePlacement } from '../node-model/node-model-format';
import { CalibrationLabel, calibrationLabel, isUnlisted, PlacementLabel, placementLabel } from './node-model-status';

/** How long after a deletion the list is read again: the worker needs a moment to take the shorter list and to report it. */
export const REMOVE_RECHECK_MS = 5000;

/** The models of one logosnode: calibration and configuration state. */
@Component({
  selector: 'app-node-models',
  standalone: true,
  imports: [DataTableComponent, ErrorMessageComponent, ModalConfirmComponent, ModalFormComponent, RouterLink, SearchableSelectComponent],
  templateUrl: './node-models.html',
  styleUrl: './node-models.scss',
  changeDetection: ChangeDetectionStrategy.Eager,
})
export class NodeModels implements OnInit {
  private readonly service = inject(ProviderManagementService);
  private recheck: ReturnType<typeof setTimeout> | undefined;

  constructor() {
    inject(DestroyRef).onDestroy(() => clearTimeout(this.recheck));
  }
  private readonly catalog = inject(ModelManagementService);

  readonly providerId = input.required<number>();

  readonly insights = signal<NodeInsights | null>(null);
  readonly loading = signal(true);
  readonly error = signal<string | null>(null);

  readonly models = computed(() => this.insights()?.models ?? []);
  readonly workerOnline = computed(() => this.insights()?.worker.online ?? false);
  readonly workerCalibrating = computed(() => this.insights()?.worker.calibrating ?? false);

  // Connect model
  readonly connectOpen = signal(false);
  readonly connectChoice = signal<string | null>(null);
  readonly connecting = signal(false);
  readonly connectError = signal<string | null>(null);
  readonly catalogLoading = signal(false);
  private readonly catalogNames = signal<string[]>([]);

  /** Catalog models the node does not list; an unlisted one may return. */
  readonly connectOptions = computed<AppSelectOption[]>(() => {
    const listed = new Set(this.models().filter((m) => !isUnlisted(m)).map((m) => m.model_name));
    return this.catalogNames()
      .filter((name) => !listed.has(name))
      .map((name) => ({ value: name, label: name }));
  });

  // Delete model
  readonly removeAsk = signal<NodeModelInsight | null>(null);
  readonly removing = signal(false);
  readonly removeError = signal<string | null>(null);
  /** Shown after a deletion if the worker still reports the model. */
  readonly removeNotice = signal<string | null>(null);

  ngOnInit(): void {
    void this.load();
  }

  /** The latest request for the list; an answer to an older one is dropped. */
  private loadToken = 0;

  async load(): Promise<void> {
    const token = ++this.loadToken;
    this.loading.set(true);
    this.error.set(null);
    try {
      const insights = await this.service.getNodeInsights(this.providerId());
      if (token === this.loadToken) {
        this.insights.set(insights);
      }
    } catch (e) {
      if (token === this.loadToken) {
        this.error.set(loadFailure(e, 'The models of this node could not be loaded.'));
      }
    } finally {
      if (token === this.loadToken) {
        this.loading.set(false);
      }
    }
  }

  async openConnect(): Promise<void> {
    this.connectChoice.set(null);
    this.connectError.set(null);
    this.connectOpen.set(true);
    this.catalogLoading.set(true);
    try {
      this.catalogNames.set((await this.catalog.getModels()).map((m) => m.name).sort());
    } catch {
      this.connectError.set('The model catalog could not be loaded.');
    } finally {
      this.catalogLoading.set(false);
    }
  }

  closeConnect(): void {
    if (!this.connecting()) {
      this.connectOpen.set(false);
    }
  }

  /** Lists the model without a placement; it shows as not calibrated. */
  async submitConnect(): Promise<void> {
    const model = this.connectChoice();
    if (!model || this.connecting()) {
      return;
    }
    const id = this.providerId();
    this.connecting.set(true);
    this.connectError.set(null);
    try {
      const config = await this.service.getNodeConfig(id);
      const entries = [...config.entries, { model_name: model, capability: {}, overrides: {} }];
      await this.service.replaceNodeConfig(id, config.revision, entries);
      this.connectOpen.set(false);
      await this.load();
    } catch (e) {
      this.connectError.set(saveFailure(e).message);
    } finally {
      this.connecting.set(false);
    }
  }

  /**
   * A model can be disconnected if the node lists it or its worker reports it. A model that the worker reports without a stored
   * configuration leaves the worker with the next save, because the worker keeps only the stored models.
   */
  canRemove(model: NodeModelInsight): boolean {
    return !isUnlisted(model);
  }

  /** The hint of the delete button: what it does, or why it does not work. */
  removeTitle(model: NodeModelInsight): string {
    if (!this.canRemove(model)) {
      return 'This model is not connected to the node. Only an earlier calibration is left.';
    }
    return this.workerOnline() ? 'Delete the model from this node' : 'The worker must be online to change its models.';
  }

  askRemove(model: NodeModelInsight, event: Event): void {
    event.preventDefault();
    event.stopPropagation();
    this.removeError.set(null);
    this.removeNotice.set(null);
    this.removeAsk.set(model);
  }

  closeRemove(): void {
    if (!this.removing()) {
      this.removeAsk.set(null);
    }
  }

  /** Disconnects the model: its stored configuration is deleted and the worker takes the shorter list. The node stops serving it. */
  async confirmRemove(): Promise<void> {
    const model = this.removeAsk();
    if (!model || this.removing()) {
      return;
    }
    const id = this.providerId();
    this.removing.set(true);
    this.removeError.set(null);
    try {
      const config = await this.service.getNodeConfig(id);
      await this.service.replaceNodeConfig(
        id,
        config.revision,
        config.entries.filter((entry) => entry.model_name !== model.model_name),
      );
      this.removeAsk.set(null);
      await this.load();
      this.checkReported(model.model_name);
      clearTimeout(this.recheck);
      this.recheck = setTimeout(() => void this.load().then(() => this.checkReported(model.model_name)), REMOVE_RECHECK_MS);
    } catch (e) {
      this.removeError.set(saveFailure(e).message);
    } finally {
      this.removing.set(false);
    }
  }

  /** Says so if the worker still reports a model whose configuration was deleted. */
  private checkReported(name: string): void {
    this.removeNotice.set(
      this.models().some((m) => m.model_name === name && !isUnlisted(m))
        ? `The configuration of ${name} is deleted, but the worker still reports the model. The worker stops reporting it when it takes the new list, which can take a few seconds. During a calibration it waits until the calibration ends.`
        : null,
    );
  }

  calibrationLabel(model: NodeModelInsight): CalibrationLabel {
    return calibrationLabel(model);
  }

  describePlacement(settings: Record<string, unknown>): string {
    return describePlacement(settings);
  }

  placementLabel(model: NodeModelInsight): PlacementLabel {
    return placementLabel(model);
  }
}
