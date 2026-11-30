import { ChangeDetectionStrategy, Component, computed, effect, inject, input, signal } from '@angular/core';
import { StatisticsService } from '../../statistics/services/statistics.service';
import type {
  RequestPhaseTiming,
  RequestLatencyRow,
  RequestLatencyScope,
} from '../../statistics/services/request-latency.models';

type Dimension = 'provider' | 'effort';
type PercentileKey = Exclude<keyof RequestPhaseTiming, 'samples'>;

const phases = [
  { name: 'Logos latency', interval: 'Arrival → provider call', p50: 'logosP50Ms', p95: 'logosP95Ms' },
  { name: 'Provider TTFT', interval: 'Provider call → first recorded signal', p50: 'providerFirstP50Ms', p95: 'providerFirstP95Ms' },
  { name: 'Response tail', interval: 'First signal → full response', p50: 'afterFirstP50Ms', p95: 'afterFirstP95Ms' },
] as const;

const efforts = ['default', 'none', 'minimal', 'low', 'medium', 'high', 'xhigh'];
function compareLabels(a: string, b: string, dimension: Dimension): number {
  if (dimension === 'effort') {
    const rank = (label: string) => efforts.includes(label) ? efforts.indexOf(label) : efforts.length;
    return rank(a) - rank(b) || a.localeCompare(b);
  }
  return a.localeCompare(b, undefined, { numeric: true });
}

function providerName(row: RequestLatencyRow): string {
  return row.providerName ?? 'Unknown provider';
}

function providerKey(row: RequestLatencyRow): string {
  return row.providerId == null ? 'name:' + providerName(row) : String(row.providerId);
}

function timing(row: RequestLatencyRow, key: PercentileKey): number | null {
  const value = row.timeline?.[key];
  return row.timeline?.samples && value != null && Number.isFinite(value) && value >= 0 ? value : null;
}

function axisLimit(max: number): number {
  if (max <= 1) return 1;
  const unit = 10 ** Math.floor(Math.log10(max));
  return Math.ceil(max / unit) * unit;
}

export function formatDelayMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms)) return '—';
  if (ms < 1000) return `${Math.round(ms)} ms`;
  return `${(ms / 1000).toFixed(1)} s`;
}

/**
 * Delay percentiles of finished requests per model, provider and reasoning
 * effort, local and cloud alike. Each phase measures a distinct interval
 * within the same set of requests with all four timestamps. For a local
 * model the effort is the one Logos sent after
 * mapping the client's value onto the levels the model supports.
 *
 * Fetched on its own call whenever the range or the page scope changes, not
 * pushed with the other aggregates: percentiles read single requests, which
 * is too much work for the push cadence.
 */
@Component({
  selector: 'app-request-latency-panel',
  standalone: true,
  templateUrl: './request-latency-panel.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './request-latency-panel.scss',
})
export class RequestLatencyPanel {
  private readonly statisticsService = inject(StatisticsService);

  /** Inclusive start of the range, ISO 8601. */
  readonly start = input.required<string>();
  /** Inclusive end of the range, ISO 8601. */
  readonly end = input.required<string>();
  readonly scope = input<RequestLatencyScope>({
    teamId: null,
    userId: null,
    providerId: null,
    apiKeyId: null,
    modelIds: [],
  });
  /**
   * Bumped by the host's Refresh. A calendar range read again within the same
   * period has the same start and end, so this is what reloads the measurements then.
   */
  readonly refresh = input(0);

  readonly rows = signal<RequestLatencyRow[]>([]);
  readonly loading = signal(true);
  readonly failed = signal(false);
  readonly providerLabel = computed(() => this.rows().every(row => row.local) ? 'Worker' : 'Provider');
  readonly chosenDimension = signal<Dimension | null>(null);
  readonly dimension = computed(() => {
    const choice = this.chosenDimension();
    if (choice) return choice;
    const rows = this.rows();
    return rows.length > 1 && rows.every(row => providerKey(row) === providerKey(rows[0])) ? 'effort' : 'provider';
  });

  readonly chosenGroup = signal('');
  readonly groups = computed(() => {
    const byProvider = this.dimension() === 'provider';
    const groups = new Map<string, { key: string; label: string; rows: RequestLatencyRow[] }>();
    for (const row of this.rows()) {
      const effort = row.reasoningEffort || 'default';
      const key = byProvider ? 'effort:' + effort : 'provider:' + providerKey(row);
      const group = groups.get(key) ?? { key, label: byProvider ? effort : providerName(row), rows: [] };
      group.rows.push(row);
      groups.set(key, group);
    }
    for (const group of groups.values()) {
      group.rows.sort((a, b) => compareLabels(this.rowLabel(a), this.rowLabel(b), this.dimension()));
    }
    return Array.from(groups.values()).sort((a, b) => compareLabels(a.label, b.label, byProvider ? 'effort' : 'provider'));
  });
  readonly group = computed(() => {
    const groups = this.groups();
    return groups.find(group => group.key === this.chosenGroup())
      ?? groups.find(group => group.rows.length > 1) ?? groups[0];
  });

  readonly charts = computed(() => {
    const rows = this.group()?.rows ?? [];
    return phases.map(phase => {
      const values = rows.map(row => ({ row, p50: timing(row, phase.p50), p95: timing(row, phase.p95) }));
      const max = values.reduce((limit, value) => Math.max(limit, value.p50 ?? -1, value.p95 ?? -1), -1);
      const limit = axisLimit(max);
      const point = (label: string, value: number | null) => ({
        label, value, position: value === null ? null : `${100 * (value / limit)}%`,
      });
      return {
        ...phase,
        limit: max < 0 ? null : limit,
        values: values.map(({ row, p50, p95 }) => ({ row, p50: point('P50', p50), p95: point('P95', p95) })),
      };
    });
  });

  rowLabel(row: RequestLatencyRow): string {
    return this.dimension() === 'provider' ? providerName(row) : row.reasoningEffort || 'default';
  }

  readonly formatDelay = formatDelayMs;

  // Every load bumps this; a response for an older range or scope must not
  // replace the rows of the current one.
  private generation = 0;

  constructor() {
    effect(() => {
      const start = this.start();
      const end = this.end();
      const scope = this.scope();
      this.refresh();
      void this.load(start, end, scope);
    });
  }

  private async load(start: string, end: string, scope: RequestLatencyScope): Promise<void> {
    const generation = ++this.generation;
    this.loading.set(true);
    this.failed.set(false);
    try {
      const stats = await this.statisticsService.getRequestLatencyStats(start, end, scope);
      if (generation !== this.generation) return;
      this.rows.set(stats.rows ?? []);
    } catch {
      if (generation !== this.generation) return;
      this.rows.set([]);
      this.failed.set(true);
    } finally {
      if (generation === this.generation) this.loading.set(false);
    }
  }
}
