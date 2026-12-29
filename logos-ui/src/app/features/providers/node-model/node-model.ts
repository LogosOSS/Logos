import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  effect,
  ElementRef,
  inject,
  OnInit,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { NgTemplateOutlet } from '@angular/common';
import { takeUntilDestroyed } from '@angular/core/rxjs-interop';
import { ActivatedRoute, RouterLink } from '@angular/router';
import { ModalConfirmComponent } from '../../../shared/components/modal/modal-confirm/modal-confirm';
import { combineLatest } from 'rxjs';

import { ProviderManagementService } from '../../../core/services/provider-management.service';
import { ErrorMessageComponent } from '../../../shared/components/error-message/error-message';
import { CalibrationResult, NodeConfig, NodeConfigEntry, NodeGpuInsight, NodeInsights, selectionMetric } from '../../../shared/models/node-config.model';
import { laneView, liveLaneMessage, servingComparison } from './node-model-serving';
import { CalibrationLabel, calibrationLabel, hasTuning } from '../node-models/node-model-status';
import {
  ADVANCED_FIELDS,
  AdvancedDraft,
  AdvancedField,
  FIELD_GROUPS,
  FieldGroup,
  advancedChanges,
  advancedErrors,
  initialAdvanced,
} from './node-model-advanced';
import {
  contextCapacity,
  ErrorItem,
  kvWindowGb,
  hasStoredPlacement,
  loadFailure,
  Placement,
  samePlacement,
  saveFailure,
  SaveFailure,
  withoutPlacement,
  withPlacement,
  withSettings,
} from './node-model-edit';
import { NodeShareDialogComponent, sharedSettingsChanged } from './node-share-dialog';
import {
  advancedSettings,
  approveRemoteCode,
  BATCHING_FLAGS,
  BATCHING_KEYS,
  flagValueOf,
  COMMIT_HASH,
  hasBareFlag,
  pinnedCommit,
  describePlacement,
  describeRecommendation,
  entrySettings,
  formatGb,
  formatSeconds,
  formatTokens,
  kvToGb,
  mbToGb,
  placementFigures,
  remoteCodeReview,
  storedSettings,
  TRUST_REMOTE_CODE_FLAG,
  withRemoteCodeApproval,
  withFlag,
} from './node-model-format';

/** How often the page reads the state again while a calibration runs. It ends without an event for this page. */
export const CALIBRATION_POLL_MS = 10000;
/** How often the page looks whether a restarted lane has loaded, and how long it waits for that. */
export const LANE_RELOAD_POLL_MS = 3000;
export const LANE_RELOAD_TIMEOUT_MS = 5 * 60 * 1000;
/** The page reads again at these delays after a save (ms). */
export const SETTLE_REREAD_MS = [3000, 8000];
const CONTEXT_MIN = 1024;

/** One model on one logosnode: its configuration and what Logos measured. */
@Component({
  selector: 'app-node-model',
  standalone: true,
  imports: [ErrorMessageComponent, ModalConfirmComponent, NgTemplateOutlet, NodeShareDialogComponent, RouterLink],
  templateUrl: './node-model.html',
  styleUrls: ['../node-page.scss', './node-model.scss'],
  changeDetection: ChangeDetectionStrategy.Eager,
})
export class NodeModel implements OnInit {
  private readonly service = inject(ProviderManagementService);
  private readonly route = inject(ActivatedRoute);
  private readonly destroyRef = inject(DestroyRef);

  readonly providerId = signal<number | null>(null);
  readonly modelName = signal('');
  readonly providerName = signal('');
  readonly config = signal<NodeConfig | null>(null);
  readonly insights = signal<NodeInsights | null>(null);
  readonly loading = signal(true);
  readonly error = signal<string | null>(null);

  readonly insight = computed(() => this.insights()?.models.find((m) => m.model_name === this.modelName()) ?? null);
  readonly entry = computed(() => this.config()?.entries.find((e) => e.model_name === this.modelName()));
  readonly workerOnline = computed(() => this.insights()?.worker.online ?? false);
  readonly settings = computed(() => entrySettings(this.entry()));
  readonly advanced = computed(() => advancedSettings(this.entry()));
  readonly label = computed<CalibrationLabel | null>(() => {
    const insight = this.insight();
    return insight ? calibrationLabel(insight) : null;
  });
  readonly tuning = computed(() => {
    const insight = this.insight();
    return insight !== null && hasTuning(insight, storedSettings(this.entry()));
  });
  readonly recommendation = computed(() => this.insight()?.benchmark?.best_eligible ?? null);
  /** The measured result of the tensor-parallel size being edited or placed, else the one the lane uses. */
  readonly result = computed(() => {
    const results = this.insight()?.calibration.results ?? [];
    const tp = this.draft()?.tp ?? this.saved()?.tp;
    return results.find((r) => r.tp === tp) ?? results.find((r) => r.active) ?? results[0] ?? null;
  });

  readonly kvGb = computed(() => kvToGb(this.settings()['kv_cache_memory_bytes']));

  /** What the page shows: the draft while editing, else the stored placement. */
  readonly placement = computed<Placement | null>(() => this.draft() ?? this.saved());
  /** The best benchmark run, eligible or not. */
  readonly bestRun = computed(() => {
    const b = this.insight()?.benchmark;
    return b ? (b.best_eligible ?? b.best_observed) : null;
  });
  readonly bestTp = computed(() => Number(this.recommendation()?.settings['tensor_parallel_size']) || null);
  readonly bestKv = computed(() => kvToGb(this.recommendation()?.settings['kv_cache_memory_bytes']));
  readonly bestCtx = computed(() => Number(this.recommendation()?.settings['max_model_len']) || null);
  /** The measured sizes while editing, the placed one while viewing. */
  readonly tpTiles = computed(() => {
    const all = this.insight()?.calibration.results ?? [];
    if (this.editing()) {
      return all;
    }
    const tp = this.placement()?.tp;
    const placed = all.filter((r) => r.tp === tp);
    return placed.length > 0 ? placed : all.filter((r) => r.active);
  });
  /** The largest context the sliders show: the limit of the model, else the best the sweep reached. */
  readonly ctxMax = computed(() => {
    const limit = this.insight()?.calibration.context_limit;
    const sweep = Math.max(0, ...(this.result()?.pairs.map((p) => p.max_model_len ?? 0) ?? [0]));
    return Math.max(1024, limit ?? sweep);
  });
  readonly kvTicks = computed(() => {
    const w = this.window();
    if (!w) {
      return [];
    }
    const step = w.max <= 6 ? 1 : 2;
    const ticks: { label: string; pct: number }[] = [];
    for (let v = 0; v < w.max; v += step) {
      if (v === 0 || (w.max - v) / w.max > 0.08) {
        ticks.push({ label: v === 0 ? '0 GB' : String(v), pct: (v / w.max) * 100 });
      }
    }
    ticks.push({ label: `${w.max} GB`, pct: 100 });
    return ticks;
  });
  /** The smallest context the sliders and the field take; the scale starts here, not at 0. */
  readonly ctxMin = CONTEXT_MIN;
  /** Where a context length lies on the slider, in percent of the track. */
  ctxPct(tokens: number): number {
    const span = Math.max(1, this.ctxMax() - CONTEXT_MIN);
    return Math.min(100, Math.max(0, ((tokens - CONTEXT_MIN) / span) * 100));
  }
  readonly ctxTicks = computed(() => {
    const max = this.ctxMax();
    const ticks: { label: string; pct: number }[] = [{ label: `${CONTEXT_MIN / 1024}k`, pct: 0 }];
    for (let v = 32768; v < max * 0.92; v += 32768) {
      ticks.push({ label: `${v / 1024}k`, pct: this.ctxPct(v) });
    }
    ticks.push({ label: `${Math.round(max / 1024)}k`, pct: 100 });
    return ticks;
  });
  /** How far the filled part of the KV cache slider reaches, in percent of the track. */
  readonly kvFill = computed(() => {
    const w = this.window();
    const p = this.placement();
    const band = this.kvBand();
    return w && p && band ? Math.max(0, (p.kvGb / w.max) * 100 - band.left) : 0;
  });
  /** Where the measured window lies on the KV cache slider, in percent. */
  readonly kvBand = computed(() => {
    const w = this.window();
    return w ? { left: (w.min / w.max) * 100, width: ((w.max - w.min) / w.max) * 100 } : null;
  });
  /** How far the context can go at the chosen KV cache size, in percent of the slider. */
  readonly ctxBand = computed(() => {
    const cap = this.capacity() ?? this.capacityAtPlacement();
    return cap ? this.ctxPct(cap) : 100;
  });
  readonly capacityAtPlacement = computed(() => {
    const p = this.placement();
    const r = this.result();
    return p && r ? contextCapacity(r.pairs, p.kvGb, this.insight()?.calibration.context_limit) : null;
  });
  /** Figures that follow from the placement being edited or shown. */
  readonly figures = computed(() => this.figuresFor(this.placement()));
  /** The same figures for what is stored: the side card shows these and changes only after a save. */
  readonly savedFigures = computed(() => this.figuresFor(this.saved()));

  /**
   * The memory a placement takes. The measured total already holds the cache the calibration gave vLLM,
   * so that part is replaced by the chosen cache, not added to. Without it the measured total stands.
   */
  private usedMemoryMb(r: CalibrationResult, p: Placement): number | null {
    if (r.base_residency_mb == null) {
      return null;
    }
    const measured = (r.measured_kv_mb ?? 0) * r.tp;
    return measured > 0 && measured < r.base_residency_mb
      ? r.base_residency_mb - measured + p.kvGb * 1024 * p.tp
      : r.base_residency_mb;
  }

  private figuresFor(p: Placement | null): { value: string; caption: string }[] {
    const results = this.insight()?.calibration.results ?? [];
    const r = results.find((x) => x.tp === p?.tp) ?? this.result();
    if (!p || !r) {
      return [];
    }
    const gb = (mb: number) => (mb / 1024).toFixed(1);
    const out: { value: string; caption: string }[] = [];
    const usedMb = this.usedMemoryMb(r, p);
    const gpuMb = this.insights()?.gpus.find((g) => g.total_mb)?.total_mb ?? null;
    if (usedMb !== null && gpuMb) {
      out.push({
        value: `${gb(usedMb)} of ${Math.round((gpuMb * p.tp) / 1024)} GB`,
        caption: `GPU memory · ${gb(gpuMb * p.tp - usedMb)} GB free`,
      });
    } else if (usedMb !== null) {
      out.push({ value: `${gb(usedMb)} GB`, caption: 'GPU memory' });
    }
    const cap = contextCapacity(r.pairs, p.kvGb, this.insight()?.calibration.context_limit);
    if (cap) {
      out.push({ value: `~${cap >= 1000 ? Math.round(cap / 1000) + 'k' : cap} tokens`, caption: 'Context capacity per request' });
    }
    const run = this.bestRun();
    if (run && this.matches(run.settings, p)) {
      if (run.ttft_s) {
        out.push({ value: `${run.ttft_s.toFixed(2)} s`, caption: 'Time to first token · benchmark' });
      }
      if (run.latency_s) {
        out.push({ value: `${run.latency_s.toFixed(1)} s`, caption: 'Response time · benchmark' });
      }
    }
    if (r.cold_load_time_s != null) {
      const wake = r.wake_from_sleep_time_s != null ? ` · wake from sleep ${Math.round(r.wake_from_sleep_time_s)} s` : '';
      out.push({ value: `${Math.round(r.cold_load_time_s)} s`, caption: `Cold start${wake}` });
    }
    return out;
  }

  readonly selectionMetric = selectionMetric;

  /** What a lane runs with now, as figures; for a model without a placement of its own. */
  readonly deployment = computed(() => this.insight()?.deployment);
  readonly reportedLanes = computed(() => {
    const deployment = this.deployment();
    if (deployment) return deployment.replicas;
    const insight = this.insight();
    if (!this.workerOnline() || !(insight?.running || insight?.running_settings)) return [];
    return [{ lane_id: null, configuration: { ...insight.running_settings, ...insight.running } }];
  });
  readonly reportMessage = computed(() => liveLaneMessage(this.deployment()?.status ?? (this.workerOnline() ? 'waiting' : 'offline')));
  readonly comparison = computed(() => servingComparison(this.entry(), this.reportedLanes()));
  readonly laneReports = computed(() => this.reportedLanes().map((lane, index) => ({
    name: lane.lane_id ?? `Replica ${index + 1}`,
    view: laneView(this.comparison(), index, lane),
  })));
  readonly differingLanes = computed(() => this.laneReports().filter(lane => lane.view.differs).length);

  /** True when one of the last `count` values of a lane row, the ones that drop out first, differs from the configuration. */
  hiddenDiffers(summary: { differs: boolean }[], count: number): boolean {
    return summary.slice(-count).some(value => value.differs);
  }

  readonly runningFigures = computed(() => placementFigures(this.insight()?.running));

  /** What the worker will choose when the model is loaded, as figures; from the calibration. */
  readonly expectedFigures = computed(() => placementFigures(this.insight()?.expected));

  /** The smallest KV cache the worker may choose when GPU memory is short. */
  readonly expectedKvMin = computed(() => {
    const min = this.insight()?.expected?.kv_min_mb;
    return typeof min === 'number' ? formatGb(min / 1024) : null;
  });

  /** The settings besides the placement that a lane runs with now, as text per key. */
  readonly runningSettings = computed(() => {
    const run = this.insight()?.running_settings;
    return run ? advancedSettings({ model_name: '', capability: {}, overrides: run }) : [];
  });

  /** The tensor-parallel size of the best benchmark run. */
  readonly bestRunTp = computed(() => Number(this.bestRun()?.settings['tensor_parallel_size']) || null);

  /** Memory of the GPUs a size uses, in GB; 0 when the worker reports no GPU. */
  gpuSizeGb(tp: number): number {
    const mb = this.insights()?.gpus.find((g) => g.total_mb)?.total_mb ?? 0;
    return Math.round((mb * tp) / 1024);
  }

  /** Whether the serving settings of a benchmark run are this placement. */
  private matches(settings: Record<string, unknown>, p: Placement): boolean {
    const tp = Number(settings['tensor_parallel_size']);
    const kv = kvToGb(settings['kv_cache_memory_bytes']);
    const ctx = Number(settings['max_model_len']);
    // Sizes come from text like "8G" and from a slider; compare to the precision either shows.
    return tp === p.tp && kv !== null && Math.abs(kv - p.kvGb) < 0.05 && (!ctx || ctx === p.ctx);
  }

  // Editing
  readonly editing = signal(false);
  /** The revision of the configuration the open editor started from; the save is checked against it. */
  private editRevision: number | null = null;
  readonly draft = signal<Placement | null>(null);
  /** The admin moved TP, KV cache or context; start values do not count. */
  private readonly placementTouched = signal(false);
  readonly adv = signal<AdvancedDraft | null>(null);
  private readonly advStart = signal<AdvancedDraft | null>(null);
  readonly fields = ADVANCED_FIELDS;
  readonly groups = FIELD_GROUPS;
  readonly filter = signal('');
  readonly allOpen = signal(false);
  /** The engine settings below the first two groups show when asked for or when a filter is typed. */
  readonly showAll = computed(() => this.allOpen() || this.filter().trim() !== '');
  /** How many settings the draft sets: the fields with a value and the custom rows. */
  readonly setCount = computed(() => {
    const a = this.adv();
    return a ? Object.values(a.values).filter((v) => v.trim() !== '').length + a.custom.filter((r) => r.key.trim() !== '').length : 0;
  });
  readonly saving = signal(false);
  readonly failure = signal<SaveFailure | null>(null);
  readonly notice = signal<{ title: string; text: string } | null>(null);
  readonly calibrationStarting = signal(false);
  /** The question "Calibrate this model?" is open. */
  readonly calibrateAsk = signal(false);
  /** The question "Stop the calibration?" is open. */
  readonly stopAsk = signal(false);
  /** The lane the question "Restart this lane with the configuration?" is about. */
  readonly reloadAsk = signal<string | null>(null);
  /** The lane that is being stopped and started again. */
  readonly reloadingLane = signal<string | null>(null);
  /** The question "Retry the calibration?" is open. */
  readonly retryAsk = signal(false);
  readonly calibrationStopping = signal(false);
  readonly calibrationError = signal<string | null>(null);
  /** Which request the error belongs to: the start or the stop of a calibration. */
  readonly calibrationErrorOf = signal<'start' | 'stop'>('start');
  /** A model that is not calibrated or whose calibration is outdated can be measured now. */
  readonly canCalibrate = computed(() => {
    const status = this.insight()?.calibration.status;
    return status === 'not_calibrated' || status === 'outdated';
  });
  readonly calibrating = computed(() => this.insight()?.calibrating ?? false);
  readonly outdated = computed(() => this.insight()?.calibration.status === 'outdated');
  readonly unsupported = computed(() => this.insight()?.calibration.status === 'unsupported');
  readonly codeReview = computed(() => remoteCodeReview(this.entry()));
  readonly openedRevision = signal('');
  readonly remoteCodeRequired = computed(
    () => this.codeReview().required || (this.unsupported() && this.insight()?.calibration.reason === 'requires-trust-remote-code'),
  );
  /** Whether the model's own arguments allow custom code: the draft while editing, the stored ones otherwise. */
  readonly remoteCodeAllowed = computed(() => {
    const draft = this.adv();
    if (draft) {
      return hasBareFlag(draft.values['extra_args'] ?? '', TRUST_REMOTE_CODE_FLAG);
    }
    return !!this.approvedCommit();
  });
  /** The commit the model's arguments pin: the draft while editing, the stored ones otherwise; '' for none. */
  private readonly pinnedRemoteCommit = computed(() => {
    const draft = this.adv();
    if (draft) {
      return pinnedCommit(draft.values['extra_args'] ?? '');
    }
    const stored = storedSettings(this.entry())['extra_args'];
    return Array.isArray(stored) ? pinnedCommit(stored.map(String).join('\n')) : '';
  });
  /** The commit an approval is stored for, or '' when the stored arguments do not allow custom code. */
  readonly approvedCommit = computed(() => this.codeReview().approved);
  /** The newest commit of the repository on the Hub, or what the admin typed when the Hub cannot say. */
  readonly latestCommit = signal('');
  readonly commitLookupFailed = signal(false);
  readonly commitInput = signal('');
  /** The commit the approval is about: the one pinned once allowed, else the one the admin reviews. */
  readonly reviewedCommit = computed(() => {
    const pinned = this.pinnedRemoteCommit();
    if (this.remoteCodeAllowed() && pinned) {
      return pinned;
    }
    const typed = this.commitInput().trim().toLowerCase();
    return this.codeReview().candidate || (COMMIT_HASH.test(typed) ? typed : this.latestCommit());
  });
  readonly reviewedCommitUrl = computed(() => {
    const commit = this.reviewedCommit();
    return commit ? `https://huggingface.co/${this.modelName()}/commit/${commit}` : '';
  });
  /** The commit an admin declined for this model; it is not offered again, a later one is. */
  readonly rejectedCommit = signal('');
  readonly rejecting = signal(false);
  readonly rejectError = signal<string | null>(null);
  /** The newest commit when the approved model is pinned to an older one and nobody declined it, else ''. */
  readonly newerCommit = computed(() => {
    const approved = this.approvedCommit();
    const latest = this.latestCommit();
    return approved && latest && latest !== approved && latest !== this.rejectedCommit() ? latest : '';
  });
  readonly newerCommitUrl = computed(() => {
    const newer = this.newerCommit();
    return newer ? `https://huggingface.co/${this.modelName()}/compare/${this.approvedCommit()}...${newer}` : '';
  });
  /** Whether the draft already pins the newer commit, so the admin only has to save. */
  readonly newerCommitPinned = computed(() => !!this.newerCommit() && this.pinnedRemoteCommit() === this.newerCommit());
  readonly commitsUrl = computed(() => `https://huggingface.co/${this.modelName()}/commits/main`);
  /** The switch can be turned on only for a full commit hash; turning it off is always possible. */
  readonly canAllowRemoteCode = computed(() => this.remoteCodeAllowed() || COMMIT_HASH.test(this.reviewedCommit()));
  readonly canApproveAndSave = computed(() =>
    this.codeReview().required && !this.editing() && !this.saving() && this.canEditSettings() &&
    !this.calibrating() && !this.calibrationStarting() && COMMIT_HASH.test(this.openedRevision()) &&
    this.openedRevision() === this.reviewedCommit(),
  );
  // Polling calibration replaces the configuration object. Keep the same Hub result during review.
  private readonly commitLookupKey = computed(() => {
    if (this.codeReview().candidate) return '';
    const approval = this.approvedCommit() || (this.remoteCodeRequired() ? 'pending' : '');
    return approval ? `${this.pageKey()}:${approval}` : '';
  });
  private readonly failureBanner = viewChild<ElementRef<HTMLElement>>('failureBanner');

  /** A calibrated model can be placed while its worker can check the list. */
  readonly canEdit = computed(() => this.workerOnline() && this.result() !== null);
  /** The settings of a model can be edited before it has a calibration: only its placement needs one. */
  readonly canEditSettings = computed(() => this.workerOnline() && this.insight() !== null);
  /** A model with no measurement has no placement to show. */
  readonly measured = computed(() => this.result() !== null);
  readonly window = computed(() => kvWindowGb(this.result()));
  /** The right column has something to show: a benchmark, or the stored placement next to the one being edited. */
  readonly hasSideColumn = computed(() => !!this.insight()?.benchmark || (this.editing() && this.saved() !== null));
  readonly saved = computed<Placement | null>(() => {
    const s = this.settings();
    const kv = this.kvGb();
    const tp = Number(s['tensor_parallel_size']);
    const ctx = Number(s['max_model_len']);
    return this.insight()?.configured && kv !== null && tp > 0 && ctx > 0 ? { tp, kvGb: kv, ctx } : null;
  });
  readonly capacity = computed(() => {
    const d = this.draft();
    const r = this.result();
    return d && r ? contextCapacity(r.pairs, d.kvGb, this.insight()?.calibration.context_limit) : null;
  });
  readonly advChanges = computed(() => {
    const start = this.advStart();
    const now = this.adv();
    return start && now ? advancedChanges(start, now) : [];
  });
  /** Problems the editor finds itself, by field key or "custom:<row>". */
  readonly advErrors = computed(() => {
    const now = this.adv();
    return now ? advancedErrors(now) : {};
  });
  readonly hasAdvErrors = computed(() => Object.keys(this.advErrors()).length > 0);
  /** What the worker chooses itself: the measured top. */
  readonly defaultPlacement = computed<Placement | null>(() => {
    const active = (this.insight()?.calibration.results ?? []).find((r) => r.active);
    const window = active ? kvWindowGb(active) : null;
    if (!active || !window) return null;
    const ctx = contextCapacity(active.pairs, window.max, this.insight()?.calibration.context_limit);
    return ctx ? { tp: active.tp, kvGb: window.max, ctx } : null;
  });
  /**
   * What a save does with TP, KV cache and context: store them only when
   * moved off the default, clear them when a stored one returns to it.
   */
  readonly placementPlan = computed<'none' | 'write' | 'clear'>(() => {
    const d = this.draft();
    const s = this.saved();
    if (!d || !this.placementTouched()) return 'none';
    if (samePlacement(d, this.defaultPlacement())) return s || hasStoredPlacement(this.entry()) ? 'clear' : 'none';
    return samePlacement(d, s) ? 'none' : 'write';
  });
  readonly dirty = computed(() => this.placementPlan() !== 'none' || this.advChanges().length > 0);
  readonly changes = computed(() => {
    const d = this.draft();
    const s = this.saved();
    const plan = this.placementPlan();
    if (!d || plan === 'none') return this.advChanges();
    const out: string[] = [];
    if (plan === 'clear') {
      out.push('Placement: automatic');
    } else if (!s) {
      out.push(`TP ${d.tp}`, `KV cache ${d.kvGb} GB per GPU`, `context ${d.ctx}`);
    } else {
      if (s.tp !== d.tp) out.push(`TP ${s.tp} → ${d.tp}`);
      if (s.kvGb !== d.kvGb) out.push(`KV cache ${s.kvGb} → ${d.kvGb} GB per GPU`);
      if (s.ctx !== d.ctx) out.push(`Context ${s.ctx} → ${d.ctx}`);
    }
    return [...out, ...this.advChanges()];
  });

  readonly formatGb = formatGb;
  readonly formatSeconds = formatSeconds;
  readonly formatTokens = formatTokens;
  readonly describePlacement = describePlacement;
  readonly describeRecommendation = describeRecommendation;
  readonly mbToGb = mbToGb;

  /** The model page that last saw a calibration running; another model's page never sees its end. */
  private calibratingKey: string | null = null;
  /** The page of the last save and the number of saves so far. */
  private readonly savedPage = signal<{ page: string; count: number } | null>(null);

  constructor() {
    // The page says how a calibration ended, instead of leaving the notice of its start on the page.
    effect(() => {
      const now = this.calibrating();
      const key = this.pageKey();
      const was = this.calibratingKey === key;
      this.calibratingKey = now ? key : null;
      untracked(() => {
        if (now && this.notice()?.title === 'Calibration started') {
          // The banner "Calibrating" says it from here on.
          this.notice.set(null);
        } else if (was && !now) {
          this.noteCalibrationEnd();
        }
      });
    });
    effect((onCleanup) => {
      const model = this.modelName();
      if (!model || !this.commitLookupKey()) {
        return;
      }
      const request = new AbortController();
      onCleanup(() => request.abort());
      untracked(() => void this.lookUpCommit(model, request.signal));
    });
    effect((onCleanup) => {
      if (!this.calibrating()) {
        return;
      }
      // A change the admin is typing, or saving, must not meet a configuration that moved under it.
      const timer = setInterval(() => {
        if (!this.editing() && !this.saving()) {
          void this.tryRefresh();
        }
      }, CALIBRATION_POLL_MS);
      onCleanup(() => clearInterval(timer));
    });
    effect((onCleanup) => {
      const saved = this.savedPage();
      if (!saved) {
        return;
      }
      // Logos learns the new calibration keys a moment after a save.
      const timers = SETTLE_REREAD_MS.map((ms) =>
        setTimeout(() => {
          if (saved.page === this.pageKey() && !this.editing() && !this.saving()) {
            void this.tryRefresh();
          }
        }, ms),
      );
      onCleanup(() => timers.forEach(clearTimeout));
    });
  }

  ngOnInit(): void {
    combineLatest([this.route.paramMap, this.route.queryParamMap])
      .pipe(takeUntilDestroyed(this.destroyRef))
      .subscribe(([params, query]) => {
        const id = Number(params.get('providerId'));
        const model = query.get('model') ?? '';
        if (id !== this.providerId() || model !== this.modelName()) {
          // Another model: nothing of the editor, its notices or its errors belongs to it.
          this.resetEditing();
          this.notice.set(null);
          this.failure.set(null);
          this.calibrationError.set(null);
          // What still runs for the model left belongs to it; it must not keep this page busy.
          this.saving.set(false);
          this.calibrationStarting.set(false);
          this.calibrationStopping.set(false);
          this.calibrateAsk.set(false);
          this.shareUpdateAsk.set(false);
          this.shareUpdateFor = null;
          this.stopAsk.set(false);
          this.retryAsk.set(false);
          // What was typed or looked up about the commit of the model left must not be approved for this one.
          this.commitInput.set('');
          this.openedRevision.set('');
          this.latestCommit.set('');
          this.commitLookupFailed.set(false);
          this.rejectedCommit.set('');
          this.rejecting.set(false);
          this.rejectError.set(null);
          // A restart of the model left finishes without touching this page, so its flags are cleared here.
          this.reloadAsk.set(null);
          this.reloadingLane.set(null);
        }
        this.providerId.set(id);
        this.modelName.set(model);
        this.editRequested = query.get('edit') === 'true';
        void this.load();
      });
  }

  /** The latest request for the page data; an answer to an older one is dropped. */
  private loadToken = 0;
  private editRequested = false;

  /** The model this page shows; an action that finishes for another one leaves the page alone. */
  private pageKey(): string {
    return `${this.providerId()}:${this.modelName()}`;
  }

  private resetEditing(): void {
    this.editing.set(false);
    this.editRevision = null;
    this.draft.set(null);
    this.placementTouched.set(false);
    this.adv.set(null);
    this.advStart.set(null);
    this.filter.set('');
    this.allOpen.set(false);
  }

  async load(): Promise<void> {
    const token = ++this.loadToken;
    const id = this.providerId();
    if (id === null || Number.isNaN(id) || !this.modelName()) {
      this.loading.set(false);
      this.error.set('This page needs a node and a model.');
      return;
    }
    this.loading.set(true);
    this.error.set(null);
    try {
      const [config, insights, providers] = await Promise.all([
        this.service.getNodeConfig(id),
        this.service.getNodeInsights(id),
        this.service.getProviders(),
      ]);
      if (token !== this.loadToken) {
        return;
      }
      this.config.set(config);
      this.insights.set(insights);
      this.providerName.set(providers.find((p) => p.id === id)?.name ?? `Node ${id}`);
    } catch (e) {
      if (token === this.loadToken) {
        this.error.set(loadFailure(e, 'This model could not be loaded.'));
      }
      return;
    } finally {
      if (token === this.loadToken) {
        this.loading.set(false);
      }
    }
    if (this.editRequested) {
      this.editRequested = false;
      this.startEdit();
    }
  }

  /** Start: what is stored, else the best benchmark, else the measured top. */
  private initialPlacement(): Placement | null {
    const result = this.result();
    const window = this.window();
    if (!result || !window) {
      return null;
    }
    const stored = this.saved();
    if (stored) {
      return stored;
    }
    const best = this.recommendation()?.settings ?? {};
    // The recommended size gives the window and the context curve, so it must be a size that was measured;
    // an older recommendation may name one that is not, then the size the lane uses stands in.
    const wanted = Number(best['tensor_parallel_size']);
    const target =
      (this.insight()?.calibration.results ?? []).find((r) => r.tp === wanted && kvWindowGb(r) !== null) ?? result;
    const targetWindow = kvWindowGb(target) ?? window;
    const kv = kvToGb(best['kv_cache_memory_bytes']) ?? targetWindow.max;
    const kvGb = Math.min(targetWindow.max, Math.max(targetWindow.min, Math.round(kv)));
    const cap = contextCapacity(target.pairs, kvGb, this.insight()?.calibration.context_limit);
    const ctx = Number(best['max_model_len']) || cap || 1024;
    return { tp: target.tp, kvGb, ctx: cap ? Math.min(ctx, cap) : ctx };
  }

  startEdit(): void {
    if (!this.canEditSettings() || this.calibrating() || this.calibrationStarting()) {
      return;
    }
    // A model without a calibration has no placement: only its settings are edited.
    this.draft.set(this.initialPlacement());
    this.placementTouched.set(false);
    const settings = initialAdvanced(this.entry());
    this.adv.set(settings);
    this.advStart.set(structuredClone(settings));
    this.failure.set(null);
    this.notice.set(null);
    // A read of the page data that is still on its way must not replace what this draft starts from.
    this.loadToken++;
    this.editRevision = this.config()?.revision ?? null;
    this.editing.set(true);
  }

  cancelEdit(): void {
    if (this.saving()) {
      return;
    }
    this.editing.set(false);
    this.editRevision = null;
    this.draft.set(null);
    this.placementTouched.set(false);
    this.adv.set(null);
    this.failure.set(null);
  }

  /** Switch to another measured size: the KV cache and context move into what that size measured. */
  setTp(tp: number): void {
    const d = this.draft();
    const target = this.insight()?.calibration.results.find((r) => r.tp === tp);
    if (!d || !target || d.tp === tp) {
      return;
    }
    const window = kvWindowGb(target);
    const kvGb = window ? Math.min(window.max, Math.max(window.min, d.kvGb)) : d.kvGb;
    const cap = contextCapacity(target.pairs, kvGb, this.insight()?.calibration.context_limit);
    this.draft.set({ tp, kvGb, ctx: cap ? Math.min(d.ctx, cap) : d.ctx });
    this.placementTouched.set(true);
  }

  setKv(value: unknown): void {
    const d = this.draft();
    const window = this.window();
    const n = Math.round(Number(value));
    if (!d || !window || !Number.isFinite(n)) {
      return;
    }
    const kvGb = Math.min(window.max, Math.max(window.min, n));
    const cap = contextCapacity(this.result()!.pairs, kvGb, this.insight()?.calibration.context_limit);
    this.draft.set({ ...d, kvGb, ctx: cap ? Math.min(d.ctx, cap) : d.ctx });
    this.placementTouched.set(true);
  }

  setCtx(value: unknown): void {
    const d = this.draft();
    const n = Math.round(Number(value) / CONTEXT_MIN) * CONTEXT_MIN;
    if (!d || !Number.isFinite(n)) {
      return;
    }
    const cap = this.capacity();
    this.draft.set({ ...d, ctx: Math.max(CONTEXT_MIN, cap ? Math.min(n, cap) : n) });
    this.placementTouched.set(true);
  }

  /** Whether the placement being edited is the one the benchmark recommends, in every value the run recorded. */
  readonly recommendationApplied = computed(() => {
    const d = this.draft();
    const best = this.recommendation()?.settings ?? {};
    if (!d) {
      return false;
    }
    // Applying rounds and limits the values to what the editor offers; compare with that result, or a
    // recommendation the editor can only take approximately would never show as in use.
    const measuredTp = this.insight()?.calibration.results.some((r) => r.tp === Number(best['tensor_parallel_size']));
    const tp = measuredTp ? Number(best['tensor_parallel_size']) : null;
    const window = this.window();
    const wantedKv = kvToGb(best['kv_cache_memory_bytes']);
    const kv = wantedKv === null || !window ? null : Math.min(window.max, Math.max(window.min, Math.round(wantedKv)));
    const wantedCtx = Number(best['max_model_len']) || null;
    const cap = this.capacity();
    const steppedCtx = wantedCtx === null ? null : Math.round(wantedCtx / CONTEXT_MIN) * CONTEXT_MIN;
    const ctx = steppedCtx === null || !window ? null : Math.max(CONTEXT_MIN, cap ? Math.min(steppedCtx, cap) : steppedCtx);
    const values = this.adv()?.values ?? {};
    const args = (values['extra_args'] ?? '').split('\n').map((line) => line.trim());
    const batchApplied = BATCHING_KEYS.every((key) => {
      if (best[key] == null) {
        return true;
      }
      const value = String(best[key]);
      // The flag decides in the launch command; the dedicated field must not say anything else.
      return flagValueOf(args, BATCHING_FLAGS[key]) === value && (key !== 'max_num_seqs' || (values[key] ?? '').trim() === value);
    });
    return (tp === null || tp === d.tp) &&
      (kv === null || Math.abs(kv - d.kvGb) < 0.05) &&
      (ctx === null || ctx === d.ctx) &&
      batchApplied;
  });

  applyRecommendation(): void {
    if (!this.editing()) {
      this.startEdit();
    }
    const d = this.draft();
    const best = this.recommendation()?.settings ?? {};
    if (!d) {
      return;
    }
    // The batch values do not depend on a measurement; the placement does. The extra arguments come after the
    // dedicated setting in the launch command, and worker-wide arguments before them: the flag last decides.
    for (const key of BATCHING_KEYS) {
      if (best[key] == null) {
        continue;
      }
      const value = String(best[key]);
      if (key === 'max_num_seqs') {
        this.setAdv(key, value);
      }
      this.setAdv('extra_args', withFlag(this.adv()?.values['extra_args'] ?? '', BATCHING_FLAGS[key], value));
    }
    const tp = Number(best['tensor_parallel_size']);
    if (tp && this.insight()?.calibration.results.some((r) => r.tp === tp)) {
      this.setTp(tp);
    }
    if (!this.window()) {
      return;
    }
    this.setKv(kvToGb(best['kv_cache_memory_bytes']) ?? this.draft()!.kvGb);
    this.setCtx(Number(best['max_model_len']) || this.draft()!.ctx);
  }

  /** The fields of a group that match the filter. */
  fieldsOf(group: FieldGroup): AdvancedField[] {
    const q = this.filter().trim().toLowerCase();
    return this.fields.filter(
      (f) => f.group === group.id && (q === '' || f.label.toLowerCase().includes(q) || f.key.includes(q)));
  }

  /** Whether a group of the lower part has a field left after filtering. */
  groupVisible(group: FieldGroup): boolean {
    return (group.top || this.showAll()) && this.fieldsOf(group).length > 0;
  }

  isSet(key: string): boolean {
    return (this.adv()?.values[key] ?? '').trim() !== '';
  }

  /** The GPUs of this node; empty when the worker reports none. */
  nodeGpus(): NodeGpuInsight[] {
    return this.insights()?.gpus ?? [];
  }

  /** A GPU is chosen when the list names it; no list means all of them. */
  modelGpuOn(index: number): boolean {
    const text = (this.adv()?.values['gpu_devices'] ?? '').trim();
    return text === '' || text.split(',').map(Number).includes(index);
  }

  /** A tile adds or drops one GPU; all GPUs clear the setting, and the last GPU cannot be dropped. */
  toggleModelGpu(index: number): void {
    const all = this.nodeGpus().map((g) => g.index);
    const chosen = all.filter((g) => (g === index ? !this.modelGpuOn(g) : this.modelGpuOn(g)));
    if (chosen.length === 0) {
      return;
    }
    this.setAdv('gpu_devices', chosen.length === all.length ? '' : chosen.join(','));
  }

  gpuFreeGb(gpu: NodeGpuInsight): string {
    return gpu.total_mb ? `${((gpu.total_mb - (gpu.used_mb ?? 0)) / 1024).toFixed(1)} GB free` : '';
  }

  gpuUsedPct(gpu: NodeGpuInsight): number {
    return gpu.total_mb ? Math.min(100, ((gpu.used_mb ?? 0) / gpu.total_mb) * 100) : 0;
  }

  /** The switch of the approval: it edits the arguments of this model only; saving the settings applies it. */
  setRemoteCode(allowed: boolean): void {
    const commit = this.reviewedCommit();
    if (allowed && !COMMIT_HASH.test(commit)) {
      return;
    }
    if (!this.editing()) {
      this.startEdit();
    }
    this.setAdv('extra_args', withRemoteCodeApproval(this.adv()?.values['extra_args'] ?? '', allowed, commit));
  }

  private async loadRejection(model: string): Promise<void> {
    let commit = '';
    try {
      commit = (await this.service.getRemoteCodeRejection(model)).commit ?? '';
    } catch {
      // Without the answer the admin is offered the commit again: asking twice does no harm.
    }
    // An answer for the model left is not about the one shown now.
    if (model === this.modelName()) {
      this.rejectedCommit.set(commit);
    }
  }

  /** Decline the newer commit for every admin: no more offers for it, a later commit asks again. */
  async rejectNewerCommit(): Promise<void> {
    const newer = this.newerCommit();
    if (!newer || this.rejecting()) {
      return;
    }
    const model = this.modelName();
    this.rejecting.set(true);
    this.rejectError.set(null);
    try {
      await this.service.rejectRemoteCodeCommit(model, newer);
      if (model === this.modelName()) {
        this.rejectedCommit.set(newer);
      }
    } catch {
      if (model === this.modelName()) {
        this.rejectError.set('The decision could not be saved. Try again.');
      }
    } finally {
      if (model === this.modelName()) {
        this.rejecting.set(false);
      }
    }
  }

  /** Pin the newer commit in the draft: the admin reviewed the changes, and saving applies the approval. */
  approveNewerCommit(): void {
    const newer = this.newerCommit();
    if (!newer) {
      return;
    }
    if (!this.editing()) {
      this.startEdit();
    }
    this.setAdv('extra_args', withRemoteCodeApproval(this.adv()?.values['extra_args'] ?? '', true, newer));
  }

  /** Ask the Hub for the newest commit of the repository, so the admin reviews a concrete state of the code. */
  private async lookUpCommit(model: string, signal: AbortSignal): Promise<void> {
    this.latestCommit.set('');
    this.commitLookupFailed.set(false);
    try {
      // A plain request: the Logos session must not reach another site.
      const response = await fetch(`https://huggingface.co/api/models/${model}`, { signal });
      const sha = response.ok ? ((await response.json()) as { sha?: string }).sha : undefined;
      if (signal.aborted) {
        // The page moved on to another model while the Hub answered.
        return;
      }
      if (typeof sha === 'string' && COMMIT_HASH.test(sha)) {
        if (this.approvedCommit()) {
          // The decision first: the newer commit is offered only once it is known not to be declined.
          await this.loadRejection(model);
          if (signal.aborted) {
            return;
          }
        }
        this.latestCommit.set(sha);
      } else {
        this.commitLookupFailed.set(true);
      }
    } catch {
      if (!signal.aborted) {
        this.commitLookupFailed.set(true);
      }
    }
  }

  setAdv(key: string, value: string): void {
    const now = this.adv();
    if (now) this.adv.set({ ...now, values: { ...now.values, [key]: value } });
  }

  addCustom(): void {
    const now = this.adv();
    if (now) this.adv.set({ ...now, custom: [...now.custom, { key: '', value: '' }] });
  }

  removeCustom(index: number): void {
    const now = this.adv();
    if (now) this.adv.set({ ...now, custom: now.custom.filter((_, i) => i !== index) });
  }

  setCustom(index: number, part: 'key' | 'value', value: string): void {
    const now = this.adv();
    if (now) {
      this.adv.set({ ...now, custom: now.custom.map((row, i) => (i === index ? { ...row, [part]: value } : row)) });
    }
  }

  /** What is wrong with a field: our own check first, else the worker's. */
  advFieldError(key: string): string | null {
    return this.advErrors()[key] ?? this.fieldError(key)?.message ?? null;
  }

  customError(index: number): string | null {
    const row = this.adv()?.custom[index];
    return this.advErrors()[`custom:${index}`] ?? (row ? (this.fieldError(row.key.trim())?.message ?? null) : null);
  }

  /** The key the worker suggests for a custom setting it did not know. */
  customSuggestion(index: number): string | null {
    const row = this.adv()?.custom[index];
    return (row ? this.fieldError(row.key.trim())?.suggestion : null) ?? null;
  }

  /** The message of the worker about one field, if it refused it. */
  fieldError(key: string): ErrorItem | null {
    return this.failure()?.items.find((i) => i.key === key) ?? null;
  }

  /** The list a save stores: the placement only as `placementPlan` says. */
  private entriesToSave(entries: NodeConfigEntry[]): NodeConfigEntry[] {
    const model = this.modelName();
    const d = this.draft();
    const adv = this.adv();
    switch (this.placementPlan()) {
      case 'write':
        return withPlacement(entries, model, d!, adv ?? undefined);
      case 'clear':
        return adv ? withSettings(withoutPlacement(entries, model), model, adv) : withoutPlacement(entries, model);
      default:
        return adv ? withSettings(entries, model, adv) : entries;
    }
  }

  async save(): Promise<void> {
    const id = this.providerId();
    const cfg = this.config();
    const d = this.draft();
    const adv = this.adv();
    if (id === null || !cfg || (!d && !adv) || this.saving()) {
      return;
    }
    const entries = this.entriesToSave(cfg.entries);
    const page = this.pageKey();
    const model = this.modelName();
    await this.saveEntries(id, this.editRevision ?? cfg.revision, entries);
    // The save belongs to the page that started it. If the admin went to another model meanwhile, the nodes of that save are not asked about.
    if (this.failure() === null && page === this.pageKey()) {
      await this.askToUpdateShares(
        { page, id, model },
        cfg.entries.find((e) => e.model_name === model),
        entries.find((e) => e.model_name === model),
      );
    }
  }

  async approveAndSave(commit: string): Promise<void> {
    const id = this.providerId();
    const cfg = this.config();
    if (id === null || !cfg || !this.canApproveAndSave() || commit !== this.reviewedCommit()) return;
    const entries = cfg.entries.map((entry) => entry.model_name === this.modelName() ? approveRemoteCode(entry, commit) : entry);
    this.loadToken++;
    await this.saveEntries(id, cfg.revision, entries);
  }

  private async saveEntries(id: number, revision: number, entries: NodeConfigEntry[]): Promise<void> {
    const page = this.pageKey();
    this.saving.set(true);
    this.failure.set(null);
    try {
      await this.service.replaceNodeConfig(id, revision, entries);
    } catch (e) {
      if (page !== this.pageKey()) {
        return;
      }
      this.failure.set(saveFailure(e));
      queueMicrotask(() => this.failureBanner()?.nativeElement.focus());
      this.saving.set(false);
      return;
    }
    if (page !== this.pageKey()) {
      return;
    }
    // The change is stored. Whether the page can show it now is a separate question.
    this.editing.set(false);
    this.editRevision = null;
    this.draft.set(null);
    this.adv.set(null);
    const reloaded = await this.tryRefresh();
    if (page !== this.pageKey()) {
      return;
    }
    this.notice.set({
      title: 'Saved',
      text: reloaded
        ? 'The worker applies the new settings from the next lane start.'
        : 'The settings are saved, but this page could not load them again. Reload the page to see them.',
    });
    this.saving.set(false);
    this.savedPage.update((last) => ({ page, count: (last?.count ?? 0) + 1 }));
  }

  /** Loads the page data again; false when that failed, which never undoes what was stored before. */
  private async tryRefresh(): Promise<boolean> {
    try {
      await this.refresh();
      return true;
    } catch {
      return false;
    }
  }

  /** The notice for a calibration that has just ended: what the model has now. */
  private noteCalibrationEnd(): void {
    const title = this.notice()?.title;
    if (title === 'Calibration stopped' || title === 'Nothing to stop') {
      return;
    }
    const calibration = this.insight()?.calibration;
    const name = this.modelName();
    if (calibration?.status === 'calibrated') {
      this.notice.set({
        title: 'Calibration finished',
        text: `${name} is calibrated. Choose TP, KV cache and context under Edit model settings.`,
      });
    } else if (calibration?.status === 'unsupported') {
      this.notice.set({
        title: 'Calibration finished without a result',
        text: calibration.reason || `${name} cannot be calibrated on this node.`,
      });
    } else {
      this.notice.set({
        title: 'Calibration ended without a result',
        text: `${name} has no new measurement. The calibration was stopped or failed; the log of the worker has the reason.`,
      });
    }
  }

  /** Restarts a running lane in place from the stored configuration. The admin confirmed first. */
  async reloadLane(): Promise<void> {
    const laneId = this.reloadAsk();
    this.reloadAsk.set(null);
    const id = this.providerId();
    if (laneId === null || id === null || this.reloadingLane() !== null) {
      return;
    }
    const page = this.pageKey();
    this.reloadingLane.set(laneId);
    this.notice.set(null);
    let loaded = false;
    try {
      await this.service.restartLane(id, laneId);
      if (page === this.pageKey()) {
        // The button stays disabled with its loading state until the lane reports the saved values.
        this.notice.set({
          title: 'Lane restarting',
          text: 'The lane starts again with the saved configuration. The page reloads once the lane has loaded.',
        });
        loaded = await this.waitForLane(laneId, page);
        if (page === this.pageKey()) {
          this.notice.set(
            loaded
              ? { title: 'Lane restarted', text: 'The lane runs with the saved configuration now.' }
              : {
                  title: 'Lane still starting',
                  text: 'The lane has not reported the saved configuration yet. Reload the page once it has started.',
                },
          );
        }
      }
    } catch (e) {
      if (page === this.pageKey()) {
        const reason = saveFailure(e).message.replace('The configuration could not be saved.', 'The request failed.');
        this.notice.set({ title: 'Lane not restarted', text: reason });
      }
    } finally {
      if (page === this.pageKey()) {
        this.reloadingLane.set(null);
        if (loaded) {
          await this.load();
        } else {
          await this.tryRefresh();
        }
      }
    }
  }

  /** Waits until the lane serves again with the saved values; false when the page moved on or it took too long. */
  private async waitForLane(laneId: string, page: string): Promise<boolean> {
    const deadline = Date.now() + LANE_RELOAD_TIMEOUT_MS;
    while (Date.now() < deadline) {
      await this.pause(LANE_RELOAD_POLL_MS);
      if (page !== this.pageKey()) {
        return false;
      }
      // What the admin types or saves must not meet a configuration that moved under it.
      if (this.editing() || this.saving() || !(await this.tryRefresh())) {
        continue;
      }
      if (page !== this.pageKey()) {
        return false;
      }
      if (this.laneReports().some((lane) => lane.view.id === laneId && !lane.view.differs)) {
        return true;
      }
    }
    return false;
  }

  protected pause(ms: number): Promise<void> {
    return new Promise((resolve) => setTimeout(resolve, ms));
  }

  /** Stops the calibration of the node. The admin confirmed first. */
  async stopCalibration(): Promise<void> {
    this.stopAsk.set(false);
    const id = this.providerId();
    if (id === null || this.calibrationStopping()) {
      return;
    }
    const page = this.pageKey();
    this.calibrationStopping.set(true);
    this.calibrationError.set(null);
    try {
      const result = await this.service.stopCalibration(id);
      if (page !== this.pageKey()) {
        return;
      }
      this.notice.set({
        title: result.was_active ? 'Calibration stopped' : 'Nothing to stop',
        text: result.was_active
          ? 'The model in progress stays uncalibrated. Nothing partial is saved.'
          : 'No calibration was running on this node.',
      });
      await this.tryRefresh();
    } catch (e) {
      if (page === this.pageKey()) {
        this.calibrationErrorOf.set('stop');
        this.calibrationError.set(saveFailure(e).message.replace('The configuration could not be saved.', 'The calibration could not be stopped.'),
        );
      }
    } finally {
      if (page === this.pageKey()) {
        this.calibrationStopping.set(false);
      }
    }
  }

  /** The view of the nodes that share the configuration of this model is open. */
  readonly shareOpen = signal(false);
  /** The admin saved shared settings and decides whether the nodes that took the configuration follow. */
  readonly shareUpdateAsk = signal(false);
  /** The page that the update question was asked for. */
  private shareUpdateFor: string | null = null;
  /** The stored configuration of this model can be shared. */
  readonly canShare = computed(() => !!this.config()?.entries.some((e) => e.model_name === this.modelName()));

  /** Asks whether the shared nodes follow, if a save changed a setting they took and some node shares this configuration. */
  private async askToUpdateShares(
    from: { page: string; id: number; model: string },
    before: NodeConfigEntry | undefined,
    after: NodeConfigEntry | undefined,
  ): Promise<void> {
    if (!sharedSettingsChanged(before, after)) return;
    try {
      const shares = await this.service.getNodeShares(from.id, from.model);
      if (from.page === this.pageKey() && shares.nodes.some((n) => n.state === 'shared')) {
        this.shareUpdateFor = from.page;
        this.shareUpdateAsk.set(true);
      }
    } catch {
      // The save is stored. Without the list, the admin opens Share config to update the nodes.
    }
  }

  /** Gives the new settings to the nodes that took the configuration. The admin confirmed first. */
  async updateShares(): Promise<void> {
    this.shareUpdateAsk.set(false);
    const id = this.providerId();
    const page = this.pageKey();
    // The question was asked for one page. A confirmation on another page updates nothing.
    if (id === null || this.shareUpdateFor !== page) return;
    this.shareUpdateFor = null;
    try {
      const { results } = await this.service.applyNodeShares(id, this.modelName());
      if (page !== this.pageKey()) return;
      const failed = results.filter((r) => !r.ok);
      this.notice.set(
        failed.length === 0
          ? { title: 'Shared nodes updated', text: `${results.length} node(s) took the new settings. Each node keeps its own TP, KV cache and context length.` }
          : { title: 'Some nodes were not updated', text: failed.map((r) => r.error).join(' ') },
      );
    } catch {
      if (page === this.pageKey()) {
        this.notice.set({ title: 'Update failed', text: 'The shared nodes could not be updated.' });
      }
    }
  }

  /** Asks the worker to measure this model now. The admin confirmed first. */
  async calibrate(): Promise<void> {
    this.calibrateAsk.set(false);
    const id = this.providerId();
    if (id === null || this.calibrationStarting() || !this.canCalibrate()) {
      return;
    }
    await this.startCalibration(
      () => this.service.calibrateModel(id, this.modelName()),
      'This model does not need calibration.',
      'The calibration could not be started.',
    );
  }

  /**
   * Drops the verdict "unsupported" and measures the model again, for a worker whose engine may support it now.
   * The admin confirmed first.
   */
  async retryCalibration(): Promise<void> {
    this.retryAsk.set(false);
    const id = this.providerId();
    if (id === null || this.calibrationStarting() || !this.unsupported()) {
      return;
    }
    await this.startCalibration(
      () => this.service.retryCalibration(id, this.modelName()),
      'The worker did not start a calibration of this model.',
      'The calibration could not be retried.',
    );
  }

  /** Sends a request that starts a calibration and shows what it answered, then reads the state again. */
  private async startCalibration(
    request: () => Promise<{ message?: string; count?: number }>,
    nothingStarted: string,
    failed: string,
  ): Promise<void> {
    const page = this.pageKey();
    this.calibrationStarting.set(true);
    this.calibrationError.set(null);
    try {
      const result = await request();
      if (page !== this.pageKey()) {
        return;
      }
      if (result.count === 0) {
        this.calibrationErrorOf.set('start');
        this.calibrationError.set(result.message || nothingStarted);
      } else {
        this.notice.set({
          title: 'Calibration started',
          text: 'The worker measures this model now. This takes several minutes; the page shows the result when it is done.',
        });
      }
      // Whether the status can be read again does not change that the calibration started.
      await this.tryRefresh();
    } catch (e) {
      if (page === this.pageKey()) {
        this.calibrationErrorOf.set('start');
        this.calibrationError.set(saveFailure(e).message.replace('The configuration could not be saved.', failed));
        // A refusal can mean the page shows an old state, e.g. a verdict another admin already dropped.
        await this.tryRefresh();
      }
    } finally {
      if (page === this.pageKey()) {
        this.calibrationStarting.set(false);
      }
    }
  }

  /** After a conflict: take the newer list and leave the editor. */
  async reloadAfterConflict(): Promise<void> {
    const page = this.pageKey();
    this.saving.set(true);
    try {
      await this.refresh();
      if (page !== this.pageKey()) {
        return;
      }
      this.editing.set(false);
      this.editRevision = null;
      this.draft.set(null);
      this.placementTouched.set(false);
      this.adv.set(null);
      this.failure.set(null);
    } catch (e) {
      if (page === this.pageKey()) {
        this.failure.set(saveFailure(e));
      }
    } finally {
      if (page === this.pageKey()) {
        this.saving.set(false);
      }
    }
  }

  /** Loads config and insights again; the answer counts only while no newer request was made. */
  private async refresh(): Promise<void> {
    const token = ++this.loadToken;
    const id = this.providerId()!;
    try {
      const [config, insights] = await Promise.all([this.service.getNodeConfig(id), this.service.getNodeInsights(id)]);
      if (token !== this.loadToken) {
        return;
      }
      this.config.set(config);
      this.insights.set(insights);
      this.loading.set(false);
    } catch (e) {
      if (token === this.loadToken) {
        this.loading.set(false);
      }
      throw e;
    }
  }
}
