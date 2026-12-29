import {
  AfterViewChecked,
  ChangeDetectionStrategy,
  Component,
  EventEmitter,
  HostListener,
  Input,
  OnChanges,
  Output,
  effect,
  inject,
  signal,
} from '@angular/core';
import { NgTemplateOutlet, SlicePipe, TitleCasePipe } from '@angular/common';
import { FormsModule } from '@angular/forms';
import { EmptyStateComponent } from '../../../../shared/components/empty-state/empty-state';
import { ErrorMessageComponent } from '../../../../shared/components/error-message/error-message';
import { ModelProfileRadarComponent } from '../../../../shared/components/model-profile-radar/model-profile-radar';
import { TeamManagementService } from '../../../../core/services/team-management.service';
import { ModelManagementService } from '../../../../core/services/model-management.service';
import { ThemeService } from '../../../../core/services/theme.service';
import {
  AiLlmCallRecommendation,
  AiWorkflow,
  AiWorkflowStep,
  ObjectiveKey,
  RecommendedSlo,
  TeamWorkflowsResponse,
} from '../../../../shared/models/team.model';
import { Model } from '../../../../shared/models/model.model';
import { KeySlo, SLO_OPTIONS, SloOption, sloLabel } from '../key-slo';
import { quoteFlowchartLabels } from './mermaid-labels';
import { linkNodes, mermaidNodeId, nodeLabel, numberedSteps, stepKey as buildStepKey } from './step-links';

const OBJECTIVE_KEYS: ObjectiveKey[] = ['latency', 'quality', 'price'];

function defaultPriorityForSlo(slo: string | null | undefined): ObjectiveKey[] {
  switch ((slo ?? '').trim()) {
    case 'ux-critical':
      return ['latency', 'quality', 'price'];
    case 'ux-background':
      return ['price', 'quality', 'latency'];
    default:
      return ['quality', 'latency', 'price'];
  }
}

function normalizePriority(raw: string[] | null | undefined, slo?: string): ObjectiveKey[] {
  const seen = new Set<string>();
  const ordered: ObjectiveKey[] = [];
  for (const item of raw ?? []) {
    const key = String(item).trim().toLowerCase();
    if ((OBJECTIVE_KEYS as string[]).includes(key) && !seen.has(key)) {
      ordered.push(key as ObjectiveKey);
      seen.add(key);
    }
  }
  if (ordered.length === 0) {
    return defaultPriorityForSlo(slo);
  }
  for (const key of OBJECTIVE_KEYS) {
    if (!seen.has(key)) ordered.push(key);
  }
  return ordered;
}

/**
 * Team → Workflows.
 *
 * Latest AI-workflow analyses for linked repositories: Mermaid diagrams and
 * SLO / objective-priority recommendations that owners confirm or change.
 */
/** The tier of a call nobody has decided: the orchestrator serves it as background. */
const DEFAULT_SLO: KeySlo = 'ux-background';

@Component({
  selector: 'app-workflows-tab',
  standalone: true,
  imports: [
    FormsModule,
    NgTemplateOutlet,
    SlicePipe,
    TitleCasePipe,
    ErrorMessageComponent,
    ModelProfileRadarComponent,
    EmptyStateComponent,
  ],
  templateUrl: './workflows-tab.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './workflows-tab.scss',
})
export class WorkflowsTabComponent implements OnChanges, AfterViewChecked {
  @Input() teamId!: number;
  @Input() canEdit = false;
  /** Asks the team page to show its Repositories tab, where a repository is linked. */
  @Output() openRepositories = new EventEmitter<void>();

  private teamService = inject(TeamManagementService);
  private modelService = inject(ModelManagementService);
  private theme = inject(ThemeService);
  private diagramsDirty = false;
  private mermaidReady: Promise<typeof import('mermaid')> | null = null;
  private renderQueue: Promise<void> = Promise.resolve();
  /** Avoid wiping diagrams on the first theme effect before load() paints them. */
  private themeWatchStarted = false;
  /** Bumped on theme toggle so Angular re-runs AfterViewChecked to re-paint Mermaid. */
  private readonly diagramEpoch = signal(0);

  loading = signal(true);
  loadError = signal('');
  actionError = signal('');
  data = signal<TeamWorkflowsResponse | null>(null);
  reviewingId = signal<number | null>(null);
  overrideSlo = signal<Record<number, KeySlo>>({});
  savingModelId = signal<number | null>(null);
  /** Workflow id currently being edited in the Mermaid textarea. */
  editingDiagramId = signal<number | null>(null);
  /** Draft Mermaid while editing; keyed by workflow id. */
  diagramDraft = signal<Record<number, string>>({});
  savingDiagramId = signal<number | null>(null);
  reviewingProposalId = signal<number | null>(null);
  /** name/alias (lower) → model, for spider charts beside detected models */
  private modelsByName = signal<Map<string, Model>>(new Map());

  /** The pending-call finder: open once the chip was clicked, then stepped through like the find bar of a browser. */
  pendingNavOpen = signal(false);
  pendingIndex = signal(0);
  pendingTotal = signal(0);

  readonly sloOptions = SLO_OPTIONS;
  readonly sloLabel = sloLabel;
  constructor() {
    // Mermaid paints node fills/text at initialize time; follow Logos theme.
    effect(() => {
      this.theme.isDark();
      if (!this.themeWatchStarted) {
        this.themeWatchStarted = true;
        return;
      }
      this.diagramsDirty = true;
      this.diagramEpoch.update((n) => n + 1);
    });
  }

  ngOnChanges(): void {
    if (this.teamId) {
      void this.load();
    }
  }

  ngAfterViewChecked(): void {
    if (!this.diagramsDirty) return;
    this.diagramsDirty = false;
    void this.renderDiagrams();
  }

  async load(): Promise<void> {
    this.loading.set(true);
    this.loadError.set('');
    try {
      const [workflows, models] = await Promise.all([
        this.teamService.getTeamWorkflows(this.teamId),
        this.modelService.getModels().catch(() => [] as Model[]),
      ]);
      this.data.set(workflows);
      this.modelsByName.set(this.indexModels(models));
      this.diagramsDirty = true;
    } catch {
      this.loadError.set('Failed to load workflows, please refresh.');
      this.data.set(null);
    } finally {
      this.loading.set(false);
    }
  }

  workflowsForRepo(repo: TeamWorkflowsResponse['repositories'][number]): AiWorkflow[] {
    return repo.workflows ?? [];
  }

  /** The calls of one workflow in step order (pending ones are marked in their row). */
  recsForWorkflow(
    repo: TeamWorkflowsResponse['repositories'][number],
    wf: AiWorkflow,
  ): AiLlmCallRecommendation[] {
    const numbers = new Map(numberedSteps(wf.steps).map((s) => [s.step.id, s.number]));
    const order = (r: AiLlmCallRecommendation): number =>
      r.step_id == null ? Number.MAX_SAFE_INTEGER : (numbers.get(r.step_id) ?? Number.MAX_SAFE_INTEGER);
    // In step order, so the numbers read 1, 2, 3; a pending call keeps its yellow row.
    return repo.recommendations.filter((r) => r.workflow_id === wf.id).sort((x, y) => order(x) - order(y) || x.id - y.id);
  }

  /** Calls whose workflow is missing or not part of this repository's latest analysis. */
  unassignedRecs(repo: TeamWorkflowsResponse['repositories'][number]): AiLlmCallRecommendation[] {
    const ids = new Set(this.workflowsForRepo(repo).map((w) => w.id));
    return this.pendingFirst(
      repo.recommendations.filter((r) => r.workflow_id == null || !ids.has(r.workflow_id)),
    );
  }

  private pendingFirst(recs: AiLlmCallRecommendation[]): AiLlmCallRecommendation[] {
    const rank = (r: AiLlmCallRecommendation): number => (r.review_status === 'pending' ? 0 : 1);
    return [...recs].sort((a, b) => rank(a) - rank(b));
  }

  /** The step a call belongs to, when the call sits in a workflow that lists it. */
  private stepOf(wf: AiWorkflow | null, rec: AiLlmCallRecommendation): AiWorkflowStep | undefined {
    return rec.step_id == null ? undefined : wf?.steps?.find((s) => s.id === rec.step_id);
  }

  stepName(wf: AiWorkflow | null, rec: AiLlmCallRecommendation): string {
    return this.stepOf(wf, rec)?.name ?? this.fileName(rec.file_path);
  }

  /** The number of the call's step inside its workflow (1, 2, 3, ...), also shown on its diagram node. */
  stepNumber(wf: AiWorkflow | null, rec: AiLlmCallRecommendation): number | null {
    const step = this.stepOf(wf, rec);
    if (!wf || !step) return null;
    return numberedSteps(wf.steps).find((s) => s.step.id === step.id)?.number ?? null;
  }

  /** Ties the call row to its diagram node for the hover highlight. */
  stepKey(wf: AiWorkflow | null, rec: AiLlmCallRecommendation): string | null {
    const step = this.stepOf(wf, rec);
    return wf && step ? buildStepKey(wf.id, step.id) : null;
  }

  /** The chip always starts at the first pending call. */
  openPendingNav(): void {
    this.pendingNavOpen.set(true);
    this.goToPending(0);
    // Focus the bar itself, so Enter and Shift+Enter step through the calls right away.
    setTimeout(() => document.querySelector<HTMLElement>('.workflows-tab .pending-nav')?.focus());
  }

  closePendingNav(): void {
    this.pendingNavOpen.set(false);
    document.querySelectorAll('.workflows-tab .call--found').forEach((el) => el.classList.remove('call--found'));
  }

  /** Previous (-1) or next (1) pending call; after the last comes the first and the other way round. */
  stepPending(direction: -1 | 1): void {
    this.goToPending(this.pendingIndex() + direction);
  }

  private goToPending(index: number): void {
    // Read the rows now: a review or a refresh changes which calls are still pending.
    const rows = Array.from(document.querySelectorAll<HTMLElement>('.workflows-tab .call--pending'));
    this.pendingTotal.set(rows.length);
    if (rows.length === 0) {
      this.pendingNavOpen.set(false);
      return;
    }
    const at = ((index % rows.length) + rows.length) % rows.length;
    this.pendingIndex.set(at);
    const row = rows[at];
    const calm = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
    row.scrollIntoView({ behavior: calm ? 'auto' : 'smooth', block: 'center' });
    document.querySelectorAll('.workflows-tab .call--found').forEach((el) => el.classList.remove('call--found'));
    void row.offsetWidth; // restart the highlight when the same row is picked again
    row.classList.add('call--found');
  }

  /** Escape closes the finder, Enter goes to the next call and Shift+Enter to the previous one. */
  @HostListener('document:keydown', ['$event'])
  onFinderKey(event: KeyboardEvent): void {
    if (!this.pendingNavOpen()) return;
    if (event.key === 'Escape') {
      this.closePendingNav();
      return;
    }
    if (event.key !== 'Enter') return;
    const target = event.target as HTMLElement | null;
    // Fields and links keep their own Enter. A button inside the finder would step once by itself and once here.
    if (target?.closest('input, select, textarea, a, [contenteditable]')) return;
    if (target?.closest('button') && !target.closest('.pending-nav')) return;
    event.preventDefault();
    this.stepPending(event.shiftKey ? -1 : 1);
  }

  @HostListener('mouseover', ['$event'])
  onStepHover(event: MouseEvent): void {
    this.highlightStep(event.target, true);
  }

  @HostListener('mouseout', ['$event'])
  onStepLeave(event: MouseEvent): void {
    this.highlightStep(event.target, false);
  }

  /** Lights up the call row and the diagram node of one step, and only inside the workflow card they share. */
  private highlightStep(target: EventTarget | null, on: boolean): void {
    const hit = (target as Element | null)?.closest?.('[data-step-key]');
    const key = hit?.getAttribute('data-step-key');
    const card = hit?.closest('.workflow-card');
    if (!key || !card) return;
    card.querySelectorAll(`[data-step-key="${key}"]`).forEach((el) => el.classList.toggle('step-hover', on));
  }

  /**
   * Number the diagram nodes that stand for a step. Mermaid draws the SVG after the page, so this runs after each
   * paint. A node is linked to the step with the same name; other nodes stay as they are.
   */
  private linkDiagramSteps(): void {
    const workflows = new Map<number, AiWorkflow>();
    for (const repo of this.data()?.repositories ?? []) {
      for (const wf of repo.workflows ?? []) workflows.set(wf.id, wf);
    }
    document.querySelectorAll<HTMLElement>('.workflows-tab .workflow-card[data-workflow-id]').forEach((card) => {
      const wf = workflows.get(Number(card.getAttribute('data-workflow-id')));
      if (!wf) return;
      const steps = numberedSteps(wf.steps);
      const nodes = Array.from(
        card.querySelectorAll<SVGGElement>('.mermaid:not(.mermaid--proposal) svg g.node'),
      );
      const matches = linkNodes(
        steps,
        nodes.map((node) => ({
          label: nodeLabel(node),
          nodeId: node.getAttribute('data-id') ?? mermaidNodeId(node.id),
        })),
      );
      nodes.forEach((node, index) => {
        node.querySelector('.step-badge')?.remove();
        const match = matches[index];
        if (!match) {
          node.removeAttribute('data-step-key');
          return;
        }
        node.setAttribute('data-step-key', buildStepKey(wf.id, match.step.id));
        const shape = node.querySelector<SVGGraphicsElement>('rect, polygon, path');
        if (!shape) return;
        const box = shape.getBBox();
        const ns = 'http://www.w3.org/2000/svg';
        const badge = document.createElementNS(ns, 'g');
        badge.setAttribute('class', 'step-badge');
        const circle = document.createElementNS(ns, 'circle');
        circle.setAttribute('cx', String(box.x + 4));
        circle.setAttribute('cy', String(box.y + 4));
        circle.setAttribute('r', '12');
        const text = document.createElementNS(ns, 'text');
        text.setAttribute('x', String(box.x + 4));
        text.setAttribute('y', String(box.y + 4));
        text.setAttribute('text-anchor', 'middle');
        text.textContent = String(match.number);
        badge.append(circle, text);
        node.append(badge);
      });
    });
  }

  stepTag(wf: AiWorkflow | null, rec: AiLlmCallRecommendation): string | null {
    return this.stepOf(wf, rec)?.tag ?? null;
  }

  /** The file name without its directories; the full path stays in the tooltip. */
  fileName(path: string): string {
    return path.split('/').pop() || path;
  }

  pendingRecs(): AiLlmCallRecommendation[] {
    return this.data()?.pending_recommendations ?? [];
  }

  priorityFor(rec: AiLlmCallRecommendation): ObjectiveKey[] {
    if (rec.review_status !== 'pending' && rec.confirmed_objective_priority?.length) {
      return normalizePriority(rec.confirmed_objective_priority, rec.confirmed_slo ?? rec.recommended_slo);
    }
    return normalizePriority(rec.objective_priority, rec.recommended_slo);
  }

  ratingsForDetectedModel(name: string | null | undefined): Record<string, number> | null {
    if (!name?.trim()) return null;
    const model = this.modelsByName().get(name.trim().toLowerCase());
    const ratings = model?.profile_ratings;
    if (!ratings || Object.keys(ratings).length === 0) return null;
    return ratings;
  }

  /** Model names to pick from, plus whatever the analysis guessed if Logos does not know it. */
  modelOptions(rec: AiLlmCallRecommendation): string[] {
    const names = new Set([...this.modelsByName().values()].map((m) => m.name));
    const current = rec.detected_model?.trim();
    if (current) names.add(current);
    return [...names].sort((a, b) => a.localeCompare(b));
  }

  async setModel(rec: AiLlmCallRecommendation, value: string): Promise<void> {
    const model = value?.trim() || null;
    if (model === (rec.detected_model ?? null) || this.savingModelId() != null) return;
    this.savingModelId.set(rec.id);
    this.actionError.set('');
    try {
      const saved = await this.teamService.setRecommendationModel(this.teamId, rec.id, model);
      // Both lists hold their own copy of a pending recommendation.
      for (const r of this.allRecs()) {
        if (r.id === rec.id) r.detected_model = saved.detected_model ?? null;
      }
    } catch (err: unknown) {
      const detail = (err as { error?: { detail?: string } } | null)?.error?.detail;
      this.actionError.set(typeof detail === 'string' ? detail : 'Failed to save the model.');
    } finally {
      this.savingModelId.set(null);
    }
  }

  diagramSource(wf: AiWorkflow): string {
    return quoteFlowchartLabels(wf.diagram_mermaid ?? '');
  }

  proposedDiagramSource(wf: AiWorkflow): string {
    return quoteFlowchartLabels(wf.proposed_diagram_mermaid ?? '');
  }

  isEditingDiagram(wf: AiWorkflow): boolean {
    return this.editingDiagramId() === wf.id;
  }

  startEditDiagram(wf: AiWorkflow): void {
    this.editingDiagramId.set(wf.id);
    this.diagramDraft.update((m) => ({ ...m, [wf.id]: wf.diagram_mermaid ?? '' }));
    // Switching from another editor brings that workflow's <pre> back as source.
    this.diagramsDirty = true;
  }

  cancelEditDiagram(): void {
    this.editingDiagramId.set(null);
    // The restored <pre> holds Mermaid source until the next render pass.
    this.diagramsDirty = true;
  }

  setDiagramDraft(workflowId: number, value: string): void {
    this.diagramDraft.update((m) => ({ ...m, [workflowId]: value }));
  }

  async saveDiagram(wf: AiWorkflow): Promise<void> {
    if (this.savingDiagramId() != null) return;
    const draft = (this.diagramDraft()[wf.id] ?? '').trim();
    if (!draft) {
      this.actionError.set('Diagram Mermaid cannot be empty.');
      return;
    }
    this.savingDiagramId.set(wf.id);
    this.actionError.set('');
    try {
      const saved = await this.teamService.setWorkflowDiagram(this.teamId, wf.id, draft);
      this.applyWorkflow(saved);
      this.editingDiagramId.set(null);
      this.diagramsDirty = true;
    } catch (err: unknown) {
      const detail = (err as { error?: { detail?: string } } | null)?.error?.detail;
      this.actionError.set(typeof detail === 'string' ? detail : 'Failed to save the diagram.');
    } finally {
      this.savingDiagramId.set(null);
    }
  }

  async reviewDiagramProposal(wf: AiWorkflow, action: 'accept' | 'dismiss'): Promise<void> {
    if (this.reviewingProposalId() != null) return;
    this.reviewingProposalId.set(wf.id);
    this.actionError.set('');
    try {
      const saved = await this.teamService.reviewWorkflowDiagramProposal(this.teamId, wf.id, action);
      this.applyWorkflow(saved);
      this.diagramsDirty = true;
    } catch (err: unknown) {
      const detail = (err as { error?: { detail?: string } } | null)?.error?.detail;
      this.actionError.set(
        typeof detail === 'string' ? detail : 'Failed to review the diagram proposal.',
      );
    } finally {
      this.reviewingProposalId.set(null);
    }
  }

  async accept(rec: AiLlmCallRecommendation): Promise<void> {
    await this.review(rec, {
      action: 'accept',
      confirmed_objective_priority: this.priorityFor(rec),
    });
  }

  async override(rec: AiLlmCallRecommendation): Promise<void> {
    const slo = this.selectedSlo(rec);
    await this.review(rec, {
      action: 'override',
      confirmed_slo: slo,
      confirmed_objective_priority: this.priorityFor(rec),
    });
  }

  /** Picking an SLO saves it: the proposed one is an accept, any other one an override. */
  async applySlo(rec: AiLlmCallRecommendation, slo: string): Promise<void> {
    if (this.reviewingId() != null) return;
    this.setOverrideSlo(rec.id, slo);
    if (slo === rec.recommended_slo) await this.accept(rec);
    else await this.override(rec);
    // The reload shows what was saved; a pick that failed to save goes back to the saved SLO.
    this.overrideSlo.update(({ [rec.id]: _dropped, ...rest }) => rest);
  }

  useSuggested(rec: AiLlmCallRecommendation): Promise<void> {
    return this.applySlo(rec, rec.recommended_slo);
  }

  /** The link shows while the SLO that runs differs from the suggestion, or nobody has decided. */
  showUseSuggested(rec: AiLlmCallRecommendation): boolean {
    return rec.review_status === 'pending' || this.selectedSlo(rec) !== rec.recommended_slo;
  }

  /** The tiers for the SLO field; the suggestion and, until someone decides, the default are marked. */
  sloChoices(rec: AiLlmCallRecommendation): SloOption[] {
    return SLO_OPTIONS.map((opt) => {
      if (opt.value === rec.recommended_slo) return { ...opt, label: `${opt.label} – suggested` };
      if (opt.value === DEFAULT_SLO && rec.review_status === 'pending') return { ...opt, label: `${opt.label} – default` };
      return opt;
    });
  }

  /** The SLO that runs: the one just picked, else the confirmed one, else the default. */
  selectedSlo(rec: AiLlmCallRecommendation): KeySlo {
    return this.overrideSlo()[rec.id] ?? ((rec.confirmed_slo as KeySlo | null) ?? DEFAULT_SLO);
  }

  setOverrideSlo(recId: number, value: string): void {
    this.overrideSlo.update((m) => ({ ...m, [recId]: value as KeySlo }));
  }

  private allRecs(): AiLlmCallRecommendation[] {
    const data = this.data();
    if (!data) return [];
    return [...data.pending_recommendations, ...data.repositories.flatMap((r) => r.recommendations)];
  }

  private findRec(recId: number): AiLlmCallRecommendation | undefined {
    return this.allRecs().find((r) => r.id === recId);
  }

  private applyWorkflow(saved: AiWorkflow): void {
    const data = this.data();
    if (!data) return;
    for (const repo of data.repositories) {
      const idx = repo.workflows.findIndex((w) => w.id === saved.id);
      if (idx >= 0) {
        repo.workflows[idx] = { ...repo.workflows[idx], ...saved };
        this.data.set({ ...data });
        return;
      }
    }
  }

  private indexModels(models: Model[]): Map<string, Model> {
    const map = new Map<string, Model>();
    for (const m of models) {
      map.set(m.name.toLowerCase(), m);
      for (const alias of (m.aliases ?? '').split(',')) {
        const a = alias.trim().toLowerCase();
        if (a) map.set(a, m);
      }
    }
    return map;
  }

  private async review(
    rec: AiLlmCallRecommendation,
    payload: {
      action: 'accept' | 'override';
      confirmed_slo?: RecommendedSlo;
      confirmed_objective_priority?: ObjectiveKey[];
    },
  ): Promise<void> {
    if (this.reviewingId() != null) return;
    this.reviewingId.set(rec.id);
    this.actionError.set('');
    try {
      await this.teamService.reviewRecommendation(this.teamId, rec.id, payload);
      await this.load();
    } catch (err: unknown) {
      const detail = (err as { error?: { detail?: string } } | null)?.error?.detail;
      this.actionError.set(
        typeof detail === 'string' ? detail : 'Failed to review recommendation.',
      );
    } finally {
      this.reviewingId.set(null);
    }
  }

  /**
   * Paint the diagrams, one pass at a time. A pass that started while another was still drawing
   * used to reset and repaint the same <pre> elements, which left a diagram as source text.
   */
  private renderDiagrams(): Promise<void> {
    this.renderQueue = this.renderQueue.then(() => this.paintDiagrams());
    return this.renderQueue;
  }

  private async paintDiagrams(): Promise<void> {
    try {
      this.resetProcessedDiagrams();
      if (!this.mermaidReady) {
        this.mermaidReady = import('mermaid');
      }
      let mod: typeof import('mermaid');
      try {
        mod = await this.mermaidReady;
      } catch (error) {
        // The chunk did not load (for example the app was updated while this page stayed open).
        // Do not keep the failed promise: the next pass loads it again.
        this.mermaidReady = null;
        console.warn('Mermaid did not load; the workflow diagrams stay as source.', error);
        return;
      }
      const mermaid = mod.default;
      // No "Syntax error" bomb in place of a diagram that does not parse.
      // The diagrams take their colors and font from the app's design tokens (which switch with the theme),
      // not from one of Mermaid's built-in grey themes. Re-initialize on every paint so a theme toggle sticks.
      const style = getComputedStyle(document.body);
      const token = (name: string): string => `rgb(${style.getPropertyValue(name).trim().split(/\s+/).join(', ')})`;
      mermaid.initialize({
        startOnLoad: false,
        securityLevel: 'strict',
        theme: 'base',
        themeVariables: {
          fontFamily: style.fontFamily,
          fontSize: '14px',
          primaryColor: token('--color-background-200'),
          primaryBorderColor: token('--color-outline-300'),
          primaryTextColor: token('--color-typography-0'),
          lineColor: token('--color-typography-500'),
          textColor: token('--color-typography-0'),
          edgeLabelBackground: token('--color-background-100'),
        },
        suppressErrorRendering: true,
      });
      // One at a time: a diagram that still fails to parse keeps its source
      // visible and must not stop the others from rendering.
      const nodes = document.querySelectorAll<HTMLElement>('.workflows-tab .mermaid:not([data-processed])');
      for (const node of Array.from(nodes)) {
        try {
          await mermaid.run({ nodes: [node] });
        } catch {
          // A failed run leaves the node marked as processed with the source inside. Restore it
          // and try once more, in case the failure was a layout that was not ready yet.
          this.restoreSource(node);
          await new Promise<void>((resolve) => setTimeout(resolve, 50));
          try {
            await mermaid.run({ nodes: [node] });
          } catch (error) {
            this.restoreSource(node);
            console.warn('A workflow diagram did not render; its source stays visible.', error);
          }
        }
      }
      this.linkDiagramSteps();
    } catch {
      // Leave <pre class="mermaid"> source visible if render fails or mermaid is unavailable.
    }
  }

  private restoreSource(node: HTMLElement): void {
    const source = node.getAttribute('data-diagram-source');
    node.removeAttribute('data-processed');
    // Drop Mermaid's generated id so the next run does not collide.
    node.removeAttribute('id');
    if (source != null) node.textContent = source;
  }

  /**
   * Mermaid replaces each <pre> with an SVG and marks it processed. To switch
   * themes we restore the source from data-diagram-source and clear the flag.
   */
  private resetProcessedDiagrams(): void {
    document.querySelectorAll<HTMLElement>('.workflows-tab .mermaid[data-processed]').forEach((node) => {
      if (node.getAttribute('data-diagram-source') == null) return;
      this.restoreSource(node);
    });
  }
}
