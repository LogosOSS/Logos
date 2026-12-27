import { BenchmarkSelectionMetrics } from '../../shared/models/node-config.model';
import { Component, Input, OnChanges, OnDestroy, SimpleChanges, TemplateRef, computed, inject, input, output, signal, viewChild } from '@angular/core';
import { HttpClient, HttpErrorResponse } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import { FormsModule } from '@angular/forms';
import { ModalConfirmComponent } from '../../shared/components/modal/modal-confirm/modal-confirm';
import { RouterLink } from '@angular/router';
import { requestDatasetLabel } from './benchmark-configuration';

interface SavedWorkload { id: string; name: string; request_count: number; provenance: string; created_at?: string; }
interface WorkloadChoice { id: string; label: string; snapshotLabel: string }
interface WorkloadGroup { key: string; name: string; choices: WorkloadChoice[] }

function groupWorkloads(workloads: SavedWorkload[]): WorkloadGroup[] {
  const groups = new Map<string, WorkloadGroup>();
  for (const workload of workloads) {
    // Saved workload names use the middle dot to separate the family from version and sampling details.
    const name = workload.name.split(' · ')[0].trim() || 'Saved requests';
    const key = JSON.stringify([workload.provenance, name]);
    const prefix = workload.provenance === 'production' ? 'Production · ' : '';
    const group = groups.get(key) ?? { key, name: prefix + name, choices: [] };
    const dataset = requestDatasetLabel(workload);
    const count = `${workload.request_count} requests`;
    const details = dataset.split(' · ').slice(1).map(part => part.replace(/^frozen (\d{4}-\d{2}-\d{2})$/, '$1'));
    group.choices.push({ id: workload.id, label: `${prefix}${dataset} · ${count}`, snapshotLabel: [...details, count].join(' · ') });
    groups.set(key, group);
  }
  for (const group of groups.values()) {
    const choices = group.choices;
    group.choices = choices.map(choice => {
      const matches = choices.filter(other => other.id !== choice.id && other.snapshotLabel === choice.snapshotLabel);
      if (!matches.length) return choice;
      const prefix = choice.id.slice(0, 8);
      const identifier = matches.some(other => other.id.startsWith(prefix)) ? choice.id : prefix;
      return { ...choice, label: `${choice.label} · ${identifier}`, snapshotLabel: `${identifier} · ${choice.snapshotLabel}` };
    });
  }
  return [...groups.values()];
}

type NightlyWindow = { start: string; end: string; benchmark_start_cutoff: string; timezone: string };

export interface NightlyStatus {
  workload_policy?: { kind: 'selected' | 'recent_user'; username?: string; request_count?: number; ready?: boolean; error?: string | null };
  workload_id?: string | null;
  workloads?: SavedWorkload[];
  optimizer?: { production_adoption?: BenchmarkSelectionMetrics & { benchmark_id: number; baseline_id: number }; reference_id?: number; best_benchmark_id?: number; iterations?: number; nightly_session?: { date: string; rounds: number; successful_configurations: number; production_adoption?: { benchmark_id: number } } };
  window?: NightlyWindow;
  enabled: boolean;
  status: string;
  recovery_required: boolean;
  worker_ready?: boolean;
  deployment?: { status?: string };
  report: { configuration?: number; attempt?: number; status: string; reason?: string; benchmark_id?: number; job_id?: number }[];
}

@Component({
  selector: 'app-nightly-benchmarks',
  standalone: true,
  imports: [ModalConfirmComponent, RouterLink, FormsModule],
  templateUrl: './nightly-benchmarks.html',
  styleUrl: './nightly-benchmarks.scss',
})
export class NightlyBenchmarks implements OnChanges, OnDestroy {
  @Input({ required: true }) pairId!: number;
  @Input({ required: true }) providerName!: string;
  readonly availability = input<'online' | 'offline' | 'unavailable' | 'unknown'>();
  readonly selected = input(false);
  readonly connectionLabel = computed(() => {
    const deployment = this.state()?.deployment?.status;
    if (deployment === 'offline') return 'Offline';
    if (deployment && deployment !== 'unreachable') return 'Online';
    if (deployment === 'unreachable') return 'Unreachable';
    const status = this.availability();
    if (status === 'online' || status === 'unavailable') return 'Online';
    return status === 'offline' ? 'Offline' : 'Connection unknown';
  });
  readonly selectionChange = output<void>();
  readonly details = viewChild.required<TemplateRef<unknown>>('details');
  private readonly http = inject(HttpClient);
  readonly state = signal<NightlyStatus | null>(null);
  readonly workloadGroups = computed(() => groupWorkloads(this.state()?.workloads ?? []));
  readonly activeWorkloadLabel = computed(() => {
    const id = this.state()?.workload_id;
    if (!id) return 'Hugging Face · GSM8K';
    return this.workloadGroups().flatMap(group => group.choices).find(choice => choice.id === id)?.label ?? `Saved dataset · ${id}`;
  });
  private pendingGroup: string | null = null;
  readonly confirming = signal(false);
  readonly saving = signal(false);
  readonly error = signal<string | null>(null);
  selectedWorkload: string | null = null;
  sourceEdited = false;
  lookbackDays: 1 | 3 | 7 | null = null;
  readonly sourceNotice = signal<string | null>(null);
  private version = 0;
  private timer?: ReturnType<typeof setTimeout>;
  private destroyed = false;

  ngOnChanges(changes: SimpleChanges): void {
    if (changes['selected'] && !this.selected()) this.discardWorkloadEdits();
    if (!changes['pairId']) return;
    this.version++;
    this.state.set(null);
    this.selectedWorkload = null;
    this.pendingGroup = null;
    this.sourceEdited = false;
    this.lookbackDays = null;
    this.sourceNotice.set(null);
    this.saving.set(false);
    this.error.set(null);
    this.confirming.set(false);
    clearTimeout(this.timer);
    void this.refresh();
  }

  ngOnDestroy(): void {
    this.destroyed = true;
    this.version++;
    clearTimeout(this.timer);
  }

  async refresh(): Promise<void> {
    const version = this.version;
    try {
      const state = await firstValueFrom(this.http.post<NightlyStatus>(
        '/api/logosdb/model_benchmarks/nightly/status', { model_provider_id: this.pairId }));
      if (version !== this.version || this.destroyed) return;
      this.state.set(state);
      if (!this.sourceEdited) this.selectedWorkload = state.workload_id ?? null;
      if (this.error() === 'Could not load automatic benchmark status.') this.error.set(null);
    } catch {
      if (version !== this.version || this.destroyed) return;
      this.error.set('Could not load automatic benchmark status.');
    } finally {
      if (version === this.version && !this.destroyed) {
        clearTimeout(this.timer);
        this.timer = setTimeout(() => void this.refresh(), 15000);
      }
    }
  }

  get selectedGroup(): WorkloadGroup | undefined {
    return this.pendingGroup
      ? this.workloadGroups().find(group => group.key === this.pendingGroup)
      : this.workloadGroups().find(group => group.choices.some(choice => choice.id === this.selectedWorkload));
  }

  selectGroup(key: string): void {
    if (key === '' || key === 'recent') {
      this.selectWorkload(key || null);
      return;
    }
    const group = this.workloadGroups().find(item => item.key === key);
    if (!group) return;
    if (group.choices.length === 1) {
      this.selectWorkload(group.choices[0].id);
    } else {
      const activeId = this.state()?.workload_id ?? null;
      this.selectWorkload(activeId);
      if (!group.choices.some(choice => choice.id === activeId)) this.pendingGroup = key;
    }
  }

  get selectedSnapshot(): string { return this.pendingGroup ? '' : this.selectedWorkload ?? ''; }

  discardWorkloadEdits(): void {
    if (this.sourceEdited || this.pendingGroup) this.selectWorkload(this.state()?.workload_id ?? null);
    this.lookbackDays = null;
  }

  selectWorkload(id: string | null): void {
    this.pendingGroup = null;
    this.selectedWorkload = id;
    this.sourceEdited = id !== (this.state()?.workload_id ?? null);
    this.sourceNotice.set(null);
    this.error.set(null);
  }

  get enableBlocker(): string | null {
    const state = this.state();
    if (!state || state.enabled) return null;
    if (state.recovery_required) {
      return this.showRecoveryWarning ? 'Wait for worker recovery to finish.' : 'Wait for the current benchmark to stop.';
    }
    if (!state.worker_ready) return 'Connect a worker that supports automatic benchmarks.';
    if (!state.window) return 'Waiting for the maintenance window settings.';
    if (this.sourceEdited) return 'Apply your dataset to enable automatic benchmarks.';
    return null;
  }

  get showRecoveryWarning(): boolean {
    const state = this.state();
    // Active rounds save the lane configuration before changing it.
    return !!state?.recovery_required && state.status !== 'preparing' && state.status !== 'running';
  }

  get window() {
    return this.state()?.window;
  }

  requestDisable(): void {
    if (!this.state()?.enabled || this.saving()) return;
    this.error.set(null);
    this.confirming.set(true);
  }

  get automaticSource(): boolean { return this.state()?.workload_policy?.kind === 'recent_user'; }
  get sourceLocked(): boolean { return this.automaticSource || this.saving() || !!this.state()?.recovery_required || ['running', 'preparing', 'continuing'].includes(this.state()?.status ?? ''); }

  async saveSource(): Promise<void> {
    const current = this.state();
    if (!current || this.sourceLocked) return;
    const version = ++this.version;
    this.saving.set(true);
    clearTimeout(this.timer);
    try {
      let workloadId = this.selectedWorkload;
      let created: SavedWorkload | undefined;
      if (workloadId === 'recent') {
        created = await firstValueFrom(this.http.post<SavedWorkload>(
          '/api/logosdb/model_benchmarks/workloads/create', { model_provider_id: this.pairId, lookback_days: this.lookbackDays }));
        if (version !== this.version || this.destroyed) return;
        workloadId = created.id;
        if (this.sourceEdited) this.selectedWorkload = created.id;
        this.state.set({ ...current, workloads: [created, ...(current.workloads ?? []).filter(row => row.id !== workloadId)] });
      }
      const state = await firstValueFrom(this.http.post<NightlyStatus>('/api/logosdb/model_benchmarks/nightly/configure', {
        model_provider_id: this.pairId, enabled: current.enabled, expected_enabled: current.enabled,
        workload_id: workloadId, expected_workload_id: current.workload_id ?? null,
      }));
      if (version !== this.version || this.destroyed) return;
      this.state.set({ ...this.state()!, ...state });
      this.sourceNotice.set(created ? `Dataset applied · ${created.request_count} requests` : 'Dataset applied.');
      this.sourceEdited = false;
      this.error.set(null);
      await this.refresh();
    } catch (error) {
      if (version === this.version && !this.destroyed) this.showError(error);
    } finally { if (version === this.version) this.saving.set(false); }
  }

  private showError(error: unknown): void {
    this.error.set(error instanceof HttpErrorResponse && (typeof error.error?.detail === 'string' || typeof error.error?.error === 'string')
      ? (error.error.detail ?? error.error.error) : 'Could not update the request workload. Refresh and try again.');
    clearTimeout(this.timer);
    this.timer = setTimeout(() => void this.refresh(), 15000);
  }

  statusLabel(value: string): string {
    const labels: Record<string, string> = {
      scheduled: 'Waiting for the scheduled window', unavailable: 'Waiting for an available worker', preparing: 'Preparing benchmark lane', running: 'Benchmark in progress',
      waiting_for_capacity: 'Waiting for GPU capacity', capacity_deferred: 'Deferred until another maintenance window',
      continuing: 'Ready for another optimization round', completed: 'Finished — see results', disabled: 'Deactivated', success: 'Successful', failed: 'Failed',
      stalled: 'Stopped after five minutes without progress', preparation_timeout: 'Preparation timed out',
      window_closed: this.window ? `No new runs after ${this.window.benchmark_start_cutoff}` : 'Benchmark start window closed', window_closed_below_half: 'Stopped · benchmark window ended',
      calibration_pending: 'Waiting for calibration', adopted: 'Applied to production', adoption_failed: 'Adoption failed; restoring original settings',
      recovery_required: 'Worker recovery required', interrupted_recovered: 'Interrupted; worker restored',
      interrupted: 'Interrupted', cancelled: 'Cancelled', lease_lost: 'Maintenance ownership lost',
    };
    return labels[value] ?? value;
  }

  async toggleNightly(): Promise<void> {
    const state = this.state();
    if (!state || this.saving() || this.enableBlocker) return;
    if (state.enabled) {
      this.requestDisable();
    } else {
      this.error.set(null);
      await this.setEnabled(true);
    }
  }

  async confirmDisable(): Promise<void> {
    if (this.confirming() && !this.saving()) await this.setEnabled(false);
  }

  private async setEnabled(enabled: boolean): Promise<void> {
    const version = ++this.version;
    this.saving.set(true);
    clearTimeout(this.timer);
    try {
      const state = await firstValueFrom(this.http.post<NightlyStatus>(
        '/api/logosdb/model_benchmarks/nightly/configure', {
          model_provider_id: this.pairId, enabled, expected_enabled: !enabled,
        }));
      if (version !== this.version || this.destroyed) return;
      this.state.set({ ...this.state(), ...state, window: state.window ?? this.state()?.window });
      this.confirming.set(false);
      this.error.set(null);
    } catch (error) {
      if (version !== this.version || this.destroyed) return;
      this.error.set(error instanceof HttpErrorResponse && typeof error.error?.detail === 'string'
        ? error.error.detail : 'Could not change automatic benchmarks. Refresh and try again.');
    } finally {
      if (version === this.version && !this.destroyed) {
        this.saving.set(false);
        this.timer = setTimeout(() => void this.refresh(), 15000);
      }
    }
  }
}
