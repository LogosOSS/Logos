import { TestBed } from '@angular/core/testing';
import { signal } from '@angular/core';

import { TeamManagementService } from '../../../../core/services/team-management.service';
import { ModelManagementService } from '../../../../core/services/model-management.service';
import { ThemeService } from '../../../../core/services/theme.service';
import {
  AiLlmCallRecommendation,
  TeamWorkflowsResponse,
} from '../../../../shared/models/team.model';
import { WorkflowsTabComponent } from './workflows-tab';
import mermaid from 'mermaid';
vi.mock('mermaid', () => ({
  default: {
    initialize: vi.fn(),
    run: vi.fn().mockResolvedValue(undefined),
  },
}));

describe('WorkflowsTabComponent review actions', () => {
  const getTeamWorkflows = vi.fn();
  const reviewRecommendation = vi.fn();
  const setRecommendationModel = vi.fn();
  const setWorkflowDiagram = vi.fn();
  const reviewWorkflowDiagramProposal = vi.fn();
  const getModels = vi.fn();
  const isDark = signal(false);

  const pending: AiLlmCallRecommendation = {
    id: 55,
    analysis_id: 3,
    team_id: 7,
    file_path: 'src/llm.py',
    start_line: 10,
    end_line: 40,
    detected_model: 'gpt-fast',
    recommended_slo: 'ux-critical',
    objective_priority: ['latency', 'quality', 'price'],
    confidence: 0.9,
    justification: 'interactive chat',
    review_status: 'pending',
    api_key_id: 12,
  };

  const payload: TeamWorkflowsResponse = {
    team_id: 7,
    repositories: [
      {
        id: 11,
        repo_slug: 'acme/app',
        repo_url: 'https://github.com/acme/app',
        branch: 'main',
        latest_analysis: {
          id: 3,
          status: 'succeeded',
          source: 'heuristic',
          commit_sha: 'abcdef0',
        },
        workflows: [
          {
            id: 1,
            analysis_id: 3,
            name: 'chat',
            trigger_summary: 'user message',
            diagram_mermaid: 'flowchart TD\n  A-->B',
            sort_order: 0,
          },
        ],
        recommendations: [pending],
      },
    ],
    pending_recommendations: [pending],
  };

  beforeEach(() => {
    vi.clearAllMocks();
    isDark.set(false);
    // A copy per load: the component updates recommendations in place.
    getTeamWorkflows.mockImplementation(async () => structuredClone(payload));
    reviewRecommendation.mockResolvedValue({ ...pending, review_status: 'accepted' });
    getModels.mockResolvedValue([
      {
        id: 1,
        name: 'gpt-fast',
        description: null,
        tags: null,
        aliases: null,
        weight_latency: null,
        weight_accuracy: null,
        weight_cost: null,
        weight_quality: null,
        profile_ratings: { latency: 5, quality: 3, price: 4 },
      },
    ]);
    TestBed.configureTestingModule({
      providers: [
        {
          provide: TeamManagementService,
          useValue: {
            getTeamWorkflows,
            reviewRecommendation,
            setRecommendationModel,
            setWorkflowDiagram,
            reviewWorkflowDiagramProposal,
          },
        },
        {
          provide: ModelManagementService,
          useValue: { getModels },
        },
        {
          provide: ThemeService,
          useValue: { isDark, toggle: vi.fn() },
        },
      ],
    });
  });

  function setup(): WorkflowsTabComponent {
    const component = TestBed.runInInjectionContext(() => new WorkflowsTabComponent());
    component.teamId = 7;
    component.canEdit = true;
    return component;
  }

  it('loads workflows for the team', async () => {
    const component = setup();
    await component.load();
    expect(getTeamWorkflows).toHaveBeenCalledWith(7);
    expect(component.pendingRecs()).toEqual([pending]);
  });

  it('accepts with the objective priority and without choosing a key', async () => {
    const component = setup();
    await component.load();
    await component.accept(pending);
    expect(reviewRecommendation).toHaveBeenCalledWith(7, 55, {
      action: 'accept',
      confirmed_objective_priority: ['latency', 'quality', 'price'],
    });
  });

  it('saves a model the owner picks and offers the known models', async () => {
    const component = setup();
    await component.load();
    setRecommendationModel.mockResolvedValue({ ...pending, detected_model: null });
    expect(component.modelOptions({ ...pending, detected_model: 'custom-x' })).toEqual([
      'custom-x',
      'gpt-fast',
    ]);

    await component.setModel(component.pendingRecs()[0], 'gpt-fast');
    expect(setRecommendationModel).not.toHaveBeenCalled(); // unchanged

    await component.setModel(component.pendingRecs()[0], '');
    expect(setRecommendationModel).toHaveBeenCalledWith(7, 55, null);
    expect(component.pendingRecs()[0].detected_model).toBeNull();
    expect(component.data()!.repositories[0].recommendations[0].detected_model).toBeNull();
  });

  it('quotes diagram labels before Mermaid sees them', () => {
    const component = setup();
    expect(
      component.diagramSource({
        id: 1,
        name: 'chat',
        diagram_mermaid: 'flowchart TD\n  A --> J[Title LLM (deferred)]',
      } as never),
    ).toBe('flowchart TD\n  A --> J["Title LLM (deferred)"]');
  });

  it('overrides with the selected SLO', async () => {
    const component = setup();
    await component.load();
    component.setOverrideSlo(55, 'ux-background');
    await component.override(pending);
    expect(reviewRecommendation).toHaveBeenCalledWith(7, 55, {
      action: 'override',
      confirmed_slo: 'ux-background',
      confirmed_objective_priority: ['latency', 'quality', 'price'],
    });
  });

  it('changes the SLO of a reviewed call, starting from the confirmed one', async () => {
    const component = setup();
    await component.load();
    const accepted: AiLlmCallRecommendation = {
      ...pending,
      review_status: 'accepted',
      confirmed_slo: 'ux-critical',
    };
    expect(component.selectedSlo(accepted)).toBe('ux-critical');
    component.setOverrideSlo(55, 'ux-high-prio');
    expect(component.selectedSlo(accepted)).toBe('ux-high-prio');
    await component.override(accepted);
    expect(reviewRecommendation).toHaveBeenCalledWith(
      7,
      55,
      expect.objectContaining({ action: 'override', confirmed_slo: 'ux-high-prio' }),
    );
  });

  it('groups the calls under their workflow and keeps the rest apart', async () => {
    const component = setup();
    await component.load();
    const repo = component.data()!.repositories[0];
    const reviewed = { ...pending, id: 56, review_status: 'accepted' as const, workflow_id: 1 };
    const waiting = { ...pending, id: 57, workflow_id: 1 };
    const loose = { ...pending, id: 58, workflow_id: null };
    const elsewhere = { ...pending, id: 59, workflow_id: 99 };
    repo.recommendations = [reviewed, waiting, loose, elsewhere];
    const chat = repo.workflows[0];
    expect(component.recsForWorkflow(repo, chat).map((r) => r.id)).toEqual([56, 57]);
    expect(component.unassignedRecs(repo).map((r) => r.id)).toEqual([58, 59]);
  });

  it('lists the calls of a workflow in step order, calls without a step last', async () => {
    const component = setup();
    await component.load();
    const repo = component.data()!.repositories[0];
    const chat = repo.workflows[0];
    chat.steps = [
      { id: 11, name: 'First', sort_order: 0, tag: null },
      { id: 12, name: 'Second', sort_order: 1, tag: null },
      { id: 13, name: 'Third', sort_order: 2, tag: null },
    ];
    const call = (id: number, step_id: number | null) => ({ ...pending, id, workflow_id: 1, step_id });
    repo.recommendations = [call(1, 12), call(2, null), call(3, 13), call(4, 11)];
    expect(component.recsForWorkflow(repo, chat).map((r) => r.id)).toEqual([4, 1, 3, 2]);
  });

  it('saves a picked SLO: the proposed one as an accept, any other as an override', async () => {
    const component = setup();
    await component.load();
    await component.applySlo(pending, pending.recommended_slo);
    expect(reviewRecommendation).toHaveBeenLastCalledWith(7, 55, expect.objectContaining({ action: 'accept' }));
    await component.applySlo(pending, 'ux-background');
    expect(reviewRecommendation).toHaveBeenLastCalledWith(
      7,
      55,
      expect.objectContaining({ action: 'override', confirmed_slo: 'ux-background' }),
    );
  });

  it('shows ux-background as the default of a call nobody has decided, and marks the suggestion', async () => {
    const component = setup();
    await component.load();
    expect(component.selectedSlo(pending)).toBe('ux-background');
    const labels = component.sloChoices(pending).map((o) => o.label);
    expect(labels).toContain(`${pending.recommended_slo} – suggested`);
    expect(labels).toContain('ux-background – default');
    expect(component.showUseSuggested(pending)).toBe(true);
    // Once decided, background is a choice and no longer the default.
    const decided = { ...pending, review_status: 'overridden' as const, confirmed_slo: 'ux-background' as const };
    expect(component.sloChoices(decided).map((o) => o.label)).not.toContain('ux-background – default');
  });

  it('offers the suggestion only while the SLO that runs differs from it', async () => {
    const component = setup();
    await component.load();
    const same = { ...pending, review_status: 'accepted' as const, confirmed_slo: pending.recommended_slo };
    expect(component.showUseSuggested(same)).toBe(false);
    expect(component.showUseSuggested({ ...same, confirmed_slo: 'ux-background' })).toBe(true);
  });

  it('saves an edited diagram and reviews an agent proposal', async () => {
    const component = setup();
    await component.load();
    const wf = component.workflowsForRepo(component.data()!.repositories[0])[0];
    setWorkflowDiagram.mockResolvedValue({
      ...wf,
      diagram_mermaid: 'flowchart TD\n  Owner-->Edit',
      diagram_set_by_owner: true,
      proposed_diagram_mermaid: null,
    });
    component.startEditDiagram(wf);
    component.setDiagramDraft(wf.id, 'flowchart TD\n  Owner-->Edit');
    await component.saveDiagram(wf);
    expect(setWorkflowDiagram).toHaveBeenCalledWith(7, 1, 'flowchart TD\n  Owner-->Edit');
    expect(component.isEditingDiagram(wf)).toBe(false);
    expect(component.workflowsForRepo(component.data()!.repositories[0])[0].diagram_set_by_owner).toBe(
      true,
    );

    const withProposal = {
      ...wf,
      diagram_mermaid: 'flowchart TD\n  Owner-->Edit',
      diagram_set_by_owner: true,
      proposed_diagram_mermaid: 'flowchart TD\n  Agent-->New',
    };
    component.data.update((d) => {
      if (!d) return d;
      d.repositories[0].workflows[0] = withProposal;
      return { ...d };
    });
    reviewWorkflowDiagramProposal.mockResolvedValue({
      ...withProposal,
      diagram_mermaid: 'flowchart TD\n  Agent-->New',
      diagram_set_by_owner: false,
      proposed_diagram_mermaid: null,
    });
    await component.reviewDiagramProposal(withProposal, 'accept');
    expect(reviewWorkflowDiagramProposal).toHaveBeenCalledWith(7, 1, 'accept');
    expect(
      component.workflowsForRepo(component.data()!.repositories[0])[0].proposed_diagram_mermaid,
    ).toBeNull();
  });

  it('re-renders diagrams when leaving or switching the diagram editor', async () => {
    const component = setup();
    await component.load();
    const [first] = component.workflowsForRepo(component.data()!.repositories[0]);
    component['diagramsDirty'] = false;
    component.startEditDiagram(first);
    expect(component['diagramsDirty']).toBe(true);
    component['diagramsDirty'] = false;
    component.cancelEditDiagram();
    expect(component['diagramsDirty']).toBe(true);
  });

  it('resolves profile ratings for a detected model', async () => {
    const component = setup();
    await component.load();
    expect(component.ratingsForDetectedModel('gpt-fast')).toEqual({
      latency: 5,
      quality: 3,
      price: 4,
    });
  });

  it('paints the diagrams with the colors of the current theme, not a built-in Mermaid theme', async () => {
    const component = setup();
    await component.load();
    document.body.style.setProperty('--color-background-200', '237 233 254');
    document.body.style.setProperty('--color-outline-300', '196 181 253');
    document.body.style.setProperty('--color-typography-0', '36 28 59');
    document.body.style.setProperty('--color-typography-500', '95 86 136');
    document.body.style.setProperty('--color-background-100', '245 243 255');
    component['diagramsDirty'] = true;
    await component['renderDiagrams']();
    expect(mermaid.initialize).toHaveBeenLastCalledWith(
      expect.objectContaining({
        theme: 'base',
        themeVariables: expect.objectContaining({ primaryColor: 'rgb(237, 233, 254)', textColor: 'rgb(36, 28, 59)' }),
      }),
    );

    // A theme switch changes the tokens; the next paint picks the new colors up.
    document.body.style.setProperty('--color-background-200', '76 29 149');
    component['diagramsDirty'] = true;
    await component['renderDiagrams']();
    expect(mermaid.initialize).toHaveBeenLastCalledWith(
      expect.objectContaining({ themeVariables: expect.objectContaining({ primaryColor: 'rgb(76, 29, 149)' }) }),
    );
    document.body.removeAttribute('style');
  });

  it('steps through the pending calls like a find bar, starting at the first', () => {
    const host = document.createElement('div');
    host.className = 'workflows-tab';
    host.innerHTML =
      '<div class="call call--pending" id="a"></div><div class="call" id="done"></div><div class="call call--pending" id="b"></div>';
    document.body.appendChild(host);
    const scrolled: string[] = [];
    for (const el of Array.from(host.querySelectorAll<HTMLElement>('.call'))) {
      el.scrollIntoView = () => scrolled.push(el.id);
    }
    const component = setup();
    component.openPendingNav();
    expect(component.pendingNavOpen()).toBe(true);
    expect([component.pendingIndex(), component.pendingTotal()]).toEqual([0, 2]);
    component.stepPending(1);
    component.stepPending(1); // after the last one comes the first
    component.stepPending(-1); // and back from the first to the last
    expect(scrolled).toEqual(['a', 'b', 'a', 'b']);
    expect(host.querySelector('#b')?.classList.contains('call--found')).toBe(true);
    expect(host.querySelector('#a')?.classList.contains('call--found')).toBe(false);

    // Clicking the chip again starts at the first.
    component.openPendingNav();
    expect(component.pendingIndex()).toBe(0);

    // Enter steps forward, Shift+Enter back, Escape closes.
    const key = (init: KeyboardEventInit) => component.onFinderKey(new KeyboardEvent('keydown', init));
    key({ key: 'Enter' });
    expect(component.pendingIndex()).toBe(1);
    key({ key: 'Enter', shiftKey: true });
    expect(component.pendingIndex()).toBe(0);
    key({ key: 'Escape' });
    expect(component.pendingNavOpen()).toBe(false);
    key({ key: 'Enter' }); // closed: Enter does nothing
    expect(component.pendingIndex()).toBe(0);
    expect(host.querySelector('.call--found')).toBeNull();

    component.openPendingNav();
    component.closePendingNav();
    expect(component.pendingNavOpen()).toBe(false);
    host.remove();
  });

  describe('workflow steps', () => {
    // The call sits in workflow 1 and, when steps are given, belongs to step 1.
    async function render(steps: unknown, rec: Partial<AiLlmCallRecommendation> = {}): Promise<HTMLElement> {
      const withSteps = structuredClone(payload);
      const repo = withSteps.repositories[0];
      const wf = repo.workflows[0] as unknown as Record<string, unknown>;
      if (steps !== undefined) wf['steps'] = steps;
      repo.recommendations[0] = {
        ...repo.recommendations[0],
        workflow_id: 1,
        step_id: Array.isArray(steps) && steps.length > 0 ? 1 : null,
        ...rec,
      };
      getTeamWorkflows.mockImplementation(async () => structuredClone(withSteps));
      const fixture = TestBed.createComponent(WorkflowsTabComponent);
      fixture.componentInstance.teamId = 7;
      await fixture.componentInstance.load();
      fixture.detectChanges();
      return fixture.nativeElement as HTMLElement;
    }

    it('shows_the_step_name_and_tag_on_its_call', async () => {
      const el = await render([
        { id: 1, name: 'Classify', sort_order: 0, tag: 'chat.classify', recommended_slo: 'ux-critical', confirmed_slo: null },
      ]);
      const call = el.querySelector('.workflow-card .call');
      expect(call?.querySelector('.call-step')?.textContent).toContain('Classify');
      expect(call?.querySelector('code.step-tag')?.textContent?.trim()).toBe('chat.classify');
      // The step is not listed a second time above the calls.
      expect(el.querySelector('.workflow-steps')).toBeNull();
    });

    it('shows_the_confirmed_slo_on_a_reviewed_call', async () => {
      const el = await render(
        [{ id: 1, name: 'Classify', sort_order: 0, tag: 'chat.classify', recommended_slo: 'ux-critical', confirmed_slo: 'ux-high-prio' }],
        { review_status: 'accepted', confirmed_slo: 'ux-high-prio' },
      );
      expect(el.querySelector('.call .c-slo .slo-badge')?.textContent).toContain('ux-high-prio');
    });

    it('renders_no_tag_element_for_a_step_without_a_tag', async () => {
      const el = await render([
        { id: 1, name: 'Classify', sort_order: 0, tag: null, recommended_slo: 'ux-critical', confirmed_slo: null },
      ]);
      const call = el.querySelector('.workflow-card .call');
      expect(call?.querySelector('.call-step')?.textContent).toContain('Classify');
      expect(call?.querySelector('code.step-tag')).toBeNull();
    });

    it('renders_when_a_workflow_has_no_steps', async () => {
      for (const steps of [undefined, []]) {
        const el = await render(steps);
        expect(el.querySelector('.workflow-name')?.textContent).toContain('chat');
        // Without a step the call is named after its file.
        expect(el.querySelector('.workflow-card .call-step')?.textContent).toContain('llm.py');
      }
    });
  });
});
