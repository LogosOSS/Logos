import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  OnInit,
  computed,
  inject,
  signal,
} from '@angular/core';
import { CommonModule } from '@angular/common';
import { FormsModule } from '@angular/forms';
import { Router, RouterLink } from '@angular/router';
import { DeploymentService } from '../../core/services/deployment.service';
import {
  Build,
  Deployer,
  DeployerCreated,
  KeyedDeployerKind,
  DeploymentOverview,
  DeploymentPlan,
  PLAN_STATUS_LABEL,
  PlanStatus,
  STEP_STATUS_LABEL,
  TagCheck,
  earlyDownloadProblem,
  fullDate,
  nodeKindLabel,
  phaseStates,
  planTone,
  shortTag,
  stepStatusText,
  stepTone,
} from '../../shared/models/deployment.model';
import { formatDateTime, formatRelativeTime } from '../../shared/utils/date';
import { errorDetail } from '../../shared/utils/error-detail';
import { ModalConfirmComponent } from '../../shared/components/modal/modal-confirm/modal-confirm';
import { BuildPicker } from './build-picker';
import { PhaseBar } from './phase-bar';
import { StatusPill } from './status-pill';
import { CopyButton } from '../../shared/components/copy-button/copy-button';

/** How often the page reads the state again. A deployment takes minutes, so a few seconds is soon enough. */
const POLL_MS = 5000;

@Component({
  selector: 'app-deployments',
  standalone: true,
  imports: [
    CopyButton,
    CommonModule,
    FormsModule,
    RouterLink,
    ModalConfirmComponent,
    BuildPicker,
    PhaseBar,
    StatusPill,
  ],
  templateUrl: './deployments.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrls: ['./deployments-shared.scss', './deployments-fields.scss', './deployments.scss'],
})
export class Deployments implements OnInit {
  private service = inject(DeploymentService);
  private router = inject(Router);
  private destroyRef = inject(DestroyRef);

  readonly planLabel = PLAN_STATUS_LABEL;
  readonly stepLabel = STEP_STATUS_LABEL;
  readonly planTone = planTone;
  readonly stepTone = stepTone;
  readonly phaseStates = phaseStates;
  readonly stepStatusText = stepStatusText;
  readonly earlyDownloadProblem = earlyDownloadProblem;
  readonly nodeKindLabel = nodeKindLabel;
  readonly fullDate = fullDate;
  readonly age = formatRelativeTime;
  readonly dateTime = formatDateTime;
  readonly shortTag = shortTag;
  /** What a protected Logos tells the admin, in the banner and again in the dialog before a deployment starts. */
  readonly liveWarning =
    'This Logos serves real traffic. Nodes briefly leave service during updates. ' +
    'Workers attempt to restore the previous build if verification fails.';

  readonly statusChips: { value: 'all' | PlanStatus; label: string }[] = [
    { value: 'all', label: 'All' },
    { value: 'running', label: PLAN_STATUS_LABEL.running },
    { value: 'succeeded', label: PLAN_STATUS_LABEL.succeeded },
    { value: 'failed', label: PLAN_STATUS_LABEL.failed },
    { value: 'rolled_back', label: PLAN_STATUS_LABEL.rolled_back },
  ];

  // ── data ─────────────────────────────────────────────────────────────────
  overview = signal<DeploymentOverview | null>(null);
  plans = signal<DeploymentPlan[]>([]);
  /** The steps of the running plan: the list has only one dot for each step. */
  runningDetail = signal<DeploymentPlan | null>(null);
  statusFilter = signal<'all' | PlanStatus>('all');
  loading = signal(true);
  loadError = signal<string | null>(null);

  // ── the builds ───────────────────────────────────────────────────────────
  builds = signal<Build[]>([]);
  buildsLoading = signal(false);
  buildsError = signal<string | null>(null);

  // ── starting a deployment ────────────────────────────────────────────────
  tag = signal('');
  /** Until the admin chooses or types a tag, the field follows the newest build of main. */
  private tagChosen = false;
  /** What the check said about the tag that the admin wants to deploy. The dialog shows it. */
  pending = signal<TagCheck | null>(null);
  /**
   * The dialog before a deployment: on a protected Logos always, on the others only if the check has warnings.
   */
  confirmOpen = signal(false);
  starting = signal(false);
  startError = signal<string | null>(null);

  // ── abandoning ───────────────────────────────────────────────────────────
  abandonOpen = signal(false);
  abandoning = signal(false);
  abandonError = signal<string | null>(null);

  // ── deployers ────────────────────────────────────────────────────────────
  addOpen = signal(false);
  newName = signal('');
  newKind = signal<KeyedDeployerKind>('core');
  creating = signal(false);
  createError = signal<string | null>(null);
  /** The key of a deployer that was just made or given a new key. It is shown once. */
  createdKey = signal<DeployerCreated | null>(null);
  removeTarget = signal<Deployer | null>(null);
  replaceTarget = signal<Deployer | null>(null);
  deployerBusy = signal(false);
  deployerError = signal<string | null>(null);

  // ── derived ──────────────────────────────────────────────────────────────
  mlxWorkers = computed(() => this.overview()?.deployers.filter((d) => d.kind === 'worker' && d.native_mlx) ?? []);
  offlineMacs = computed(() => this.mlxWorkers().filter((d) => !d.online).map((d) => d.name));
  currentPlan = computed(() => this.plans().find((p) => p.status === 'running') ?? null);
  lastPlan = computed(() => this.plans()[0] ?? null);
  history = computed(() => {
    const filter = this.statusFilter();
    return this.plans().filter((p) => filter === 'all' || p.status === filter);
  });
  /** The listed build of the tag in the field, if it is one. */
  selectedBuild = computed(() => this.builds().find((b) => b.tag === this.tag().trim()) ?? null);
  /** The listed build that the dialog is about, if it is one. */
  pendingBuild = computed(() => this.builds().find((b) => b.tag === this.pending()?.tag) ?? null);
  confirmMessage = computed(() =>
    this.overview()?.requires_confirmation ? this.liveWarning : 'Check the warnings before you deploy.',
  );
  canAbandon = (plan: DeploymentPlan | null) => !!plan && plan.status === 'running';
  removeMessage = computed(() => {
    const target = this.removeTarget();
    if (target?.kind !== 'worker') return 'Its key stops working. The history of its deployments stays.';
    if (target.native_mlx) {
      return 'The Mac registers again automatically while connected to Logos. Its deployment history stays.';
    }
    return 'It shows up here again when its node manager asks Logos for orders. The history of its deployments stays.';
  });

  ngOnInit(): void {
    void this.load(true);
    // The builds are read once, and again when the admin asks: Logos asks GitHub for them.
    void this.loadBuilds(false);
    const timer = setInterval(() => void this.load(false), POLL_MS);
    this.destroyRef.onDestroy(() => clearInterval(timer));
  }

  // ── loading ──────────────────────────────────────────────────────────────
  async load(initial: boolean): Promise<void> {
    try {
      this.overview.set(await this.service.getOverview());
      await this.loadPlans();
      this.loadError.set(null);
    } catch (e) {
      if (initial || this.overview() === null) {
        this.loadError.set(errorDetail(e) ?? 'The deployments could not be loaded.');
      }
    } finally {
      this.loading.set(false);
    }
  }

  private async loadPlans(): Promise<void> {
    const plans = await this.service.getPlans(50);
    this.plans.set(plans);
    const running = plans.find((p) => p.status === 'running');
    this.runningDetail.set(running ? await this.service.getPlan(running.id).catch(() => null) : null);
  }

  async loadBuilds(refresh: boolean): Promise<void> {
    this.buildsLoading.set(true);
    try {
      const list = await this.service.getBuilds(refresh);
      this.builds.set(list.builds);
      this.buildsError.set(list.error);
      if (!this.tagChosen) {
        this.tag.set(list.builds.find((b) => b.pull_request === null)?.tag ?? '');
      }
    } catch (e) {
      this.buildsError.set(errorDetail(e) ?? 'Logos did not answer.');
    } finally {
      this.buildsLoading.set(false);
    }
  }

  chooseTag(tag: string): void {
    this.tagChosen = true;
    this.tag.set(tag);
    this.startError.set(null);
  }

  // ── starting ─────────────────────────────────────────────────────────────
  /**
   * The button Deploy. Logos checks the tag first. A refused tag starts nothing. A protected Logos, and a check with
   * warnings, ask in a dialog; otherwise the deployment starts at once.
   */
  async deploy(): Promise<void> {
    this.startError.set(null);
    const tag = this.tag().trim();
    if (!tag) {
      this.startError.set('Choose a build, or enter an image tag.');
      return;
    }
    this.starting.set(true);
    let check: TagCheck;
    try {
      check = await this.service.checkTag(tag);
    } catch (e) {
      this.startError.set(errorDetail(e) ?? 'The tag could not be checked.');
      return;
    } finally {
      this.starting.set(false);
    }
    if (check.refusal) {
      this.startError.set(check.refusal);
      return;
    }
    this.pending.set(check);
    if (this.overview()?.requires_confirmation || check.warnings.length > 0) {
      this.confirmOpen.set(true);
      return;
    }
    await this.start();
  }

  closeConfirm(): void {
    this.confirmOpen.set(false);
  }

  /** Start the deployment of the checked tag. The dialog calls this when the admin confirms. */
  async start(): Promise<void> {
    const check = this.pending();
    if (!check) return;
    this.starting.set(true);
    try {
      const plan = await this.service.startPlan(check.tag);
      await this.router.navigate(['/deployments', plan.id]);
    } catch (e) {
      this.startError.set(errorDetail(e) ?? 'The deployment could not be started.');
    } finally {
      this.starting.set(false);
      this.confirmOpen.set(false);
    }
  }

  // ── abandoning ───────────────────────────────────────────────────────────
  askAbandon(): void {
    this.abandonError.set(null);
    this.abandonOpen.set(true);
  }

  closeAbandon(): void {
    this.abandonOpen.set(false);
  }

  async confirmAbandon(): Promise<void> {
    const plan = this.currentPlan();
    if (!plan) return;
    this.abandoning.set(true);
    try {
      await this.service.abandonPlan(plan.id);
      this.abandonOpen.set(false);
      await this.load(false);
    } catch (e) {
      this.abandonError.set(errorDetail(e) ?? 'The deployment could not be abandoned.');
    } finally {
      this.abandoning.set(false);
    }
  }

  // ── deployers ────────────────────────────────────────────────────────────
  toggleAdd(): void {
    this.addOpen.update((open) => !open);
    this.createError.set(null);
  }

  async createDeployer(): Promise<void> {
    const name = this.newName().trim();
    if (!name) {
      this.createError.set('Enter a name for the deployer, for example the name of its host.');
      return;
    }
    this.creating.set(true);
    this.createError.set(null);
    try {
      const created = await this.service.createDeployer(name, this.newKind());
      this.createdKey.set(created);
      this.addOpen.set(false);
      this.newName.set('');
      await this.load(false);
    } catch (e) {
      this.createError.set(errorDetail(e) ?? 'The deployer could not be made.');
    } finally {
      this.creating.set(false);
    }
  }

  async confirmReplaceKey(): Promise<void> {
    const deployer = this.replaceTarget();
    if (!deployer) return;
    this.deployerBusy.set(true);
    this.deployerError.set(null);
    try {
      this.createdKey.set(await this.service.replaceDeployerKey(deployer.id));
      this.replaceTarget.set(null);
      await this.load(false);
    } catch (e) {
      this.deployerError.set(errorDetail(e) ?? 'The key could not be replaced.');
    } finally {
      this.deployerBusy.set(false);
    }
  }

  async confirmRemove(): Promise<void> {
    const deployer = this.removeTarget();
    if (!deployer) return;
    this.deployerBusy.set(true);
    this.deployerError.set(null);
    try {
      await this.service.deleteDeployer(deployer.id);
      this.removeTarget.set(null);
      await this.load(false);
    } catch (e) {
      this.deployerError.set(errorDetail(e) ?? 'The deployer could not be removed.');
    } finally {
      this.deployerBusy.set(false);
    }
  }

  closeKey(): void {
    this.createdKey.set(null);
  }

}
