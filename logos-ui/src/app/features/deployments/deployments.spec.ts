import { ComponentFixture, TestBed } from '@angular/core/testing';
import { ActivatedRoute, ParamMap, Router, convertToParamMap, provideRouter } from '@angular/router';
import { BehaviorSubject } from 'rxjs';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { DeploymentService } from '../../core/services/deployment.service';
import {
  Build,
  Deployer,
  DeploymentOverview,
  DeploymentPlan,
  DeploymentStep,
  phaseStates,
  shortTag,
  stepStatusText,
} from '../../shared/models/deployment.model';
import { DeploymentDetail } from './deployment-detail';
import { Deployments } from './deployments';

const NOW = '2026-11-07T10:00:00.000Z';
const MAIN_SHA = 'b15c83c4bfde4bc9188e32afdb1b706e56f526e0';
const PR_SHA = 'fdbf646c7c703d01ff8c4d0fd8ece7e264bb37dc';

const makeBuild = (overrides: Partial<Build> = {}): Build => ({
  tag: MAIN_SHA,
  sha: MAIN_SHA,
  title: 'Tune prefix caching',
  committed_at: NOW,
  pull_request: null,
  ...overrides,
});

const makeDeployer = (overrides: Partial<Deployer> = {}): Deployer => ({
  id: 'd-core',
  name: 'dev-core',
  kind: 'core',
  online: true,
  last_seen_at: NOW,
  version: '0.1.0',
  created_at: NOW,
  ...overrides,
});

const makeOverview = (overrides: Partial<DeploymentOverview> = {}): DeploymentOverview => ({
  requires_confirmation: false,
  deployers: [makeDeployer()],
  can_start: true,
  blocked_reason: null,
  ...overrides,
});

const makeStep = (overrides: Partial<DeploymentStep> = {}): DeploymentStep => ({
  id: 's1',
  position: 0,
  kind: 'core',
  deployer_name: 'dev-core',
  status: 'succeeded',
  phase: 'done',
  failure: null,
  message: 'now running tag pr-93',
  started_at: '2026-11-07T09:00:00.000Z',
  finished_at: '2026-11-07T09:03:20.000Z',
  last_activity_at: NOW,
  events: [{ at: '2026-11-07T09:00:01.000Z', phase: 'pulling', note: 'pulled the images' }],
  failure_logs: null,
  details: {},
  ...overrides,
});

/** A worker that waits for the core after its early download failed. */
const failedEarlyDownload = (): DeploymentStep =>
  makeStep({
    kind: 'worker',
    deployer_name: 'gpu-1',
    status: 'waiting',
    phase: null,
    message: null,
    events: [],
    details: { early_download: { state: 'failed', message: 'manifest unknown' } },
  });

const makePlan = (overrides: Partial<DeploymentPlan> = {}): DeploymentPlan => ({
  id: 'p1',
  number: 7,
  tag: 'pr-93',
  status: 'succeeded',
  initiator: 'Tobias Wasner',
  reason: null,
  abandoned_by: null,
  created_at: '2026-11-07T09:00:00.000Z',
  finished_at: '2026-11-07T09:05:00.000Z',
  last_activity_at: NOW,
  steps: [{ name: 'dev-core', kind: 'core', status: 'succeeded' }],
  step_details: null,
  ...overrides,
});

describe('Deployments', () => {
  let fixture: ComponentFixture<Deployments>;
  let component: Deployments;
  let service: Record<string, ReturnType<typeof vi.fn>>;
  let overview: DeploymentOverview;
  let plans: DeploymentPlan[];
  let builds: Build[];

  const text = (): string => (fixture.nativeElement as HTMLElement).textContent ?? '';

  async function create(): Promise<void> {
    fixture = TestBed.createComponent(Deployments);
    component = fixture.componentInstance;
    fixture.detectChanges();
    await vi.waitFor(() => expect(component.loading()).toBe(false));
    await vi.waitFor(() => expect(component.buildsLoading()).toBe(false));
    fixture.detectChanges();
  }

  beforeEach(async () => {
    overview = makeOverview();
    plans = [makePlan()];
    // A pull request build is the newest, so that the field shows that it prefers main.
    builds = [
      makeBuild({ tag: `pr-263-${PR_SHA}`, sha: PR_SHA, title: 'Download images early', pull_request: 263 }),
      makeBuild(),
    ];
    service = {
      getOverview: vi.fn().mockImplementation(async () => overview),
      getBuilds: vi.fn().mockImplementation(async () => ({ builds, error: null })),
      checkTag: vi.fn().mockImplementation(async (tag: string) => ({ tag, refusal: null, warnings: [] })),
      getPlans: vi.fn().mockImplementation(async () => plans),
      getPlan: vi.fn().mockImplementation(async (id: string) => ({
        ...(plans.find((p) => p.id === id) ?? makePlan({ id })),
        step_details: [makeStep()],
      })),
      startPlan: vi.fn().mockResolvedValue(makePlan({ id: 'new', status: 'running' })),
      abandonPlan: vi.fn().mockResolvedValue(makePlan({ status: 'failed' })),
      createDeployer: vi.fn(),
      replaceDeployerKey: vi.fn(),
      deleteDeployer: vi.fn(),
    };
    await TestBed.configureTestingModule({
      imports: [Deployments],
      providers: [provideRouter([]), { provide: DeploymentService, useValue: service }],
    }).compileComponents();
  });

  it('tells an admin how to set up a deployer when there is none, and offers nothing to start', async () => {
    overview = makeOverview({ deployers: [], can_start: false, blocked_reason: 'No deployer is set up yet.' });
    await create();
    expect(text()).toContain('No deployer is set up yet');
    expect(text()).toContain('Deployments from Logos');
    const deploy = Array.from(fixture.nativeElement.querySelectorAll('button')).find(
      (b) => (b as HTMLElement).textContent?.trim() === 'Deploy',
    ) as HTMLButtonElement;
    expect(deploy.disabled).toBe(true);
  });

  it('warns about live users on a protected Logos, and on no other', async () => {
    overview = makeOverview({ requires_confirmation: true });
    await create();
    expect(text()).toContain('Deployments on this Logos affect live users');

    overview = makeOverview();
    await component.load(false);
    fixture.detectChanges();
    expect(text()).not.toContain('affect live users');
  });

  it('lists the history with numbers and links each row to its page', async () => {
    plans = [makePlan({ id: 'a', number: 9 }), makePlan({ id: 'b', number: 8, status: 'failed' })];
    await create();
    const rows = fixture.nativeElement.querySelectorAll('a.lg-trow') as NodeListOf<HTMLAnchorElement>;
    expect(rows.length).toBe(2);
    expect(service['getPlans']).toHaveBeenCalledWith(50);
    expect(rows[0].getAttribute('href')).toBe('/deployments/a');
    expect(text()).toContain('#9');
    expect(text()).toContain('Tobias Wasner');
    expect(fixture.nativeElement.querySelector('.avatar')).toBeNull();
  });

  it('filters the history by status', async () => {
    plans = [makePlan({ id: 'a', number: 9 }), makePlan({ id: 'b', number: 8, status: 'failed' })];
    await create();
    component.statusFilter.set('failed');
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelectorAll('a.lg-trow').length).toBe(1);
  });

  it('shows the running deployment with its nodes and offers to abandon it', async () => {
    plans = [makePlan({ id: 'run', number: 12, status: 'running', finished_at: null })];
    await create();
    expect(text()).toContain('Deployment #12');
    expect(text()).toContain('View details');
    expect(text()).not.toContain('Only logos admins');
    expect(text()).toContain('Abandon deployment');
    expect(fixture.nativeElement.querySelectorAll('app-phase-bar').length).toBe(1);
  });

  it('shows on a waiting node why its early download failed', async () => {
    plans = [makePlan({ id: 'run', number: 12, status: 'running', finished_at: null })];
    service['getPlan'].mockResolvedValue(
      makePlan({ id: 'run', status: 'running', finished_at: null, step_details: [failedEarlyDownload()] }),
    );
    await create();
    expect(text()).toContain('early download failed');
    expect(text()).toContain('manifest unknown');
    expect(text()).toContain('The node tries the download again when it starts.');
  });

  it('asks in a dialog on a protected Logos, and starts only when the admin confirms', async () => {
    overview = makeOverview({ requires_confirmation: true });
    plans = [];
    await create();
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);

    await component.deploy();

    expect(component.confirmOpen()).toBe(true);
    expect(service['startPlan']).not.toHaveBeenCalled();

    await component.start();

    expect(service['startPlan']).toHaveBeenCalledWith(MAIN_SHA);
    expect(component.confirmOpen()).toBe(false);
    expect(navigate).toHaveBeenCalledWith(['/deployments', 'new']);
  });

  it('shows the dialog with the tag, and its red button starts the deployment', async () => {
    overview = makeOverview({ requires_confirmation: true });
    plans = [];
    await create();
    vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);

    await component.deploy();
    fixture.detectChanges();

    // The dialog is drawn into an overlay on document.body, outside the fixture's own DOM subtree.
    expect(document.body.textContent).toContain('Deploy b15c83c?');
    expect(document.body.textContent).toContain('Tune prefix caching');
    expect(service['startPlan']).not.toHaveBeenCalled();
    (document.querySelector('.confirm-footer .btn-danger') as HTMLButtonElement).click();
    await vi.waitFor(() => expect(service['startPlan']).toHaveBeenCalledWith(MAIN_SHA));
  });

  it('starts nothing when the admin cancels the dialog', async () => {
    overview = makeOverview({ requires_confirmation: true });
    await create();

    await component.deploy();
    component.closeConfirm();

    expect(component.confirmOpen()).toBe(false);
    expect(service['startPlan']).not.toHaveBeenCalled();
  });

  it('closes the dialog and shows why when a confirmed start fails', async () => {
    overview = makeOverview({ requires_confirmation: true });
    await create();
    service['startPlan'].mockRejectedValueOnce(new Error('refused'));

    await component.deploy();
    await component.start();

    expect(component.confirmOpen()).toBe(false);
    expect(component.startError()).not.toBeNull();
  });

  it('starts at once on a Logos that is not protected', async () => {
    plans = [];
    await create();
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);

    await component.deploy();

    expect(component.confirmOpen()).toBe(false);
    expect(service['startPlan']).toHaveBeenCalledWith(MAIN_SHA);
    expect(navigate).toHaveBeenCalledWith(['/deployments', 'new']);
  });

  it('asks about warnings on a Logos that is not protected, and deploys the checked tag', async () => {
    service['checkTag'].mockResolvedValue({
      tag: `pr-263-${PR_SHA}`,
      refusal: null,
      warnings: ['This build lacks database changes of the version that runs now (110_x.xml).'],
    });
    await create();
    vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
    component.chooseTag('pr-263');

    await component.deploy();
    fixture.detectChanges();

    expect(service['checkTag']).toHaveBeenCalledWith('pr-263');
    expect(component.confirmOpen()).toBe(true);
    expect(document.body.textContent).toContain('Check the warnings before you deploy.');
    expect(document.body.textContent).toContain('lacks database changes');
    await component.start();
    expect(service['startPlan']).toHaveBeenCalledWith(`pr-263-${PR_SHA}`);
  });

  it('shows why a build is refused, and starts and asks nothing', async () => {
    overview = makeOverview({ requires_confirmation: true });
    service['checkTag'].mockResolvedValue({ tag: MAIN_SHA, refusal: 'This Logos refuses the build.', warnings: [] });
    await create();

    await component.deploy();
    fixture.detectChanges();

    expect(component.confirmOpen()).toBe(false);
    expect(service['startPlan']).not.toHaveBeenCalled();
    expect(text()).toContain('This Logos refuses the build.');
  });

  it('shows why a tag could not be checked', async () => {
    service['checkTag'].mockRejectedValueOnce({ error: { error: 'This Logos accepts only builds of main.' } });
    await create();

    await component.deploy();

    expect(component.startError()).toBe('This Logos accepts only builds of main.');
    expect(component.starting()).toBe(false);
    expect(service['startPlan']).not.toHaveBeenCalled();
  });

  it('follows the newest build of main until the admin chooses another tag', async () => {
    await create();
    expect(component.tag()).toBe(MAIN_SHA);
    expect(text()).toContain('Tune prefix caching');

    builds = [makeBuild({ tag: PR_SHA, sha: PR_SHA, title: 'Newer' }), ...builds];
    await component.loadBuilds(true);
    expect(service['getBuilds']).toHaveBeenLastCalledWith(true);
    expect(component.tag()).toBe(PR_SHA);

    component.chooseTag('1.0.2');
    await component.loadBuilds(true);
    expect(component.tag()).toBe('1.0.2');
  });

  it('says why the list of builds may be incomplete', async () => {
    service['getBuilds'].mockResolvedValue({ builds: [], error: 'GitHub could not be reached.' });
    await create();
    expect(component.tag()).toBe('');
    expect(text()).toContain('The list of builds may be old or empty. GitHub could not be reached.');
  });

  it('shows commit hashes short, with the full one as the title', async () => {
    plans = [makePlan({ tag: MAIN_SHA })];
    await create();
    const cell = fixture.nativeElement.querySelector('.cell--tag') as HTMLElement;
    expect(cell.textContent?.trim()).toBe('b15c83c');
    expect(cell.title).toBe(MAIN_SHA);
  });

  it('shows why the page could not load', async () => {
    service['getOverview'].mockRejectedValueOnce(new Error('down'));
    await create();
    expect(component.loadError()).not.toBeNull();
    expect(text()).toContain('could not be loaded');
  });

  it('keeps the page when a later reload fails', async () => {
    await create();
    service['getOverview'].mockRejectedValueOnce(new Error('down'));
    await component.load(false);
    expect(component.loadError()).toBeNull();
    expect(component.overview()).not.toBeNull();
  });

  it('refuses to start without a tag', async () => {
    await create();
    component.chooseTag('  ');
    await component.deploy();
    expect(service['checkTag']).not.toHaveBeenCalled();
    expect(service['startPlan']).not.toHaveBeenCalled();
    expect(component.startError()).toContain('image tag');
  });

  it('shows the error when a deployment cannot be started', async () => {
    await create();
    service['startPlan'].mockRejectedValueOnce(new Error('refused'));
    await component.deploy();
    expect(component.startError()).not.toBeNull();
    expect(component.starting()).toBe(false);
  });

  describe('abandoning', () => {
    beforeEach(() => {
      plans = [makePlan({ id: 'run', number: 12, status: 'running', finished_at: null })];
    });

    it('asks first and abandons the running deployment', async () => {
      await create();
      component.askAbandon();
      expect(component.abandonOpen()).toBe(true);

      await component.confirmAbandon();

      expect(service['abandonPlan']).toHaveBeenCalledWith('run');
      expect(component.abandonOpen()).toBe(false);
    });

    it('keeps the dialog open and says why when it fails', async () => {
      await create();
      service['abandonPlan'].mockRejectedValueOnce(new Error('no'));
      component.askAbandon();
      await component.confirmAbandon();
      expect(component.abandonOpen()).toBe(true);
      expect(component.abandonError()).not.toBeNull();
      component.closeAbandon();
      expect(component.abandonOpen()).toBe(false);
    });

    it('does nothing when no deployment runs', async () => {
      plans = [makePlan()];
      await create();
      await component.confirmAbandon();
      expect(service['abandonPlan']).not.toHaveBeenCalled();
    });
  });

  describe('deployers', () => {
    const created = { deployer: makeDeployer({ id: 'd-new', name: 'prod-core', kind: 'core' }), key: 'secret-key' };

    it('makes a core deployer and shows its key once', async () => {
      service['createDeployer'].mockResolvedValue(created);
      await create();
      component.toggleAdd();
      expect(component.addOpen()).toBe(true);
      component.newName.set('  prod-core ');

      await component.createDeployer();

      expect(service['createDeployer']).toHaveBeenCalledWith('prod-core', 'core');
      expect(component.createdKey()).toEqual(created);
      expect(component.addOpen()).toBe(false);
      expect(component.newName()).toBe('');
      component.closeKey();
      expect(component.createdKey()).toBeNull();
    });

    it('identifies Macs before deployment and keeps their automatic registration separate from keys', async () => {
      const mac = makeDeployer({ id: 'm', name: 'Sample Mac', kind: 'worker', native_mlx: true, online: false, version: MAIN_SHA });
      overview = makeOverview({ deployers: [makeDeployer(), mac] });
      await create();
      expect(text()).toContain('Native MLX updates');
      expect(text()).toContain('Offline and still included in the plan: Sample Mac');
      expect(text()).toContain('MLX worker');
      expect(text()).toContain(MAIN_SHA.slice(0, 7));
      expect(fixture.nativeElement.querySelectorAll('.deployers__actions button')).toHaveLength(3);
      component.removeTarget.set(mac);
      expect(component.removeMessage()).toContain('Mac registers again');
    });

    it('offers key rotation for the core and agent worker', async () => {
      overview = makeOverview({
        deployers: [makeDeployer(), makeDeployer({ id: 'd-agent', name: 'Agent', kind: 'agent_worker' }), makeDeployer({ id: 'd-worker', name: 'GPU', kind: 'worker' })],
      });
      await create();

      const labels = Array.from(
        (fixture.nativeElement as HTMLElement).querySelectorAll('.deployers__actions button'),
      ).map((button) => button.textContent?.trim());

      expect(labels.filter((label) => label === 'New key')).toHaveLength(2);
      expect(labels.filter((label) => label === 'Remove')).toHaveLength(3);
    });

    it('asks for a name', async () => {
      await create();
      await component.createDeployer();
      expect(service['createDeployer']).not.toHaveBeenCalled();
      expect(component.createError()).toContain('name');
    });

    it('shows the error when a deployer cannot be made', async () => {
      service['createDeployer'].mockRejectedValue(new Error('exists'));
      await create();
      component.newName.set('deioma');
      await component.createDeployer();
      expect(component.createError()).not.toBeNull();
      expect(component.creating()).toBe(false);
    });

    it('gives a deployer a new key and shows it', async () => {
      service['replaceDeployerKey'].mockResolvedValue({ deployer: makeDeployer(), key: 'another' });
      await create();
      component.replaceTarget.set(makeDeployer());
      await component.confirmReplaceKey();
      expect(service['replaceDeployerKey']).toHaveBeenCalledWith('d-core');
      expect(component.createdKey()?.key).toBe('another');
      expect(component.replaceTarget()).toBeNull();
    });

    it('keeps the dialog of a new key and says why when it fails', async () => {
      service['replaceDeployerKey'].mockRejectedValue(new Error('no'));
      await create();
      component.replaceTarget.set(makeDeployer());
      await component.confirmReplaceKey();
      expect(component.deployerError()).not.toBeNull();
      expect(component.replaceTarget()).not.toBeNull();
    });

    it('removes a deployer', async () => {
      service['deleteDeployer'].mockResolvedValue(undefined);
      await create();
      component.removeTarget.set(makeDeployer());
      await component.confirmRemove();
      expect(service['deleteDeployer']).toHaveBeenCalledWith('d-core');
      expect(component.removeTarget()).toBeNull();
    });

    it('keeps the dialog of a removal and says why when it fails', async () => {
      service['deleteDeployer'].mockRejectedValue(new Error('no'));
      await create();
      component.removeTarget.set(makeDeployer());
      await component.confirmRemove();
      expect(component.deployerError()).not.toBeNull();
      expect(component.removeTarget()).not.toBeNull();
    });

    it('does nothing for a key or a removal that nobody chose', async () => {
      await create();
      await component.confirmReplaceKey();
      await component.confirmRemove();
      expect(service['replaceDeployerKey']).not.toHaveBeenCalled();
      expect(service['deleteDeployer']).not.toHaveBeenCalled();
    });

    it('copies the key to the clipboard', async () => {
      const writeText = vi.fn().mockResolvedValue(undefined);
      Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
      try {
        await create();
        component.createdKey.set(created);
        fixture.detectChanges();
        const button = document.querySelector<HTMLButtonElement>('.reveal button.btn-copy')!;
        button.click();
        await fixture.whenStable();
        expect(writeText).toHaveBeenCalledWith('secret-key');
        expect(button.textContent).toContain('Copied');

        writeText.mockRejectedValueOnce(new Error('denied'));
        button.click();
        await fixture.whenStable();
        expect(button.textContent).toContain('Copy failed');
      } finally {
        Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
      }
    });

    it('copies nothing when there is no key', async () => {
      await create();
      expect(document.querySelector('.reveal button.btn-copy')).toBeNull();
    });
  });
});

/** A route that keeps its component when the id changes, as the router does between two deployments. */
function routeOf(id: string) {
  const params = new BehaviorSubject<ParamMap>(convertToParamMap({ id }));
  return {
    snapshot: { paramMap: params.value },
    paramMap: params.asObservable(),
    goTo(next: string) {
      this.snapshot = { paramMap: convertToParamMap({ id: next }) };
      params.next(this.snapshot.paramMap);
    },
  };
}

describe('DeploymentDetail', () => {
  let fixture: ComponentFixture<DeploymentDetail>;
  let service: Record<string, ReturnType<typeof vi.fn>>;
  let route: ReturnType<typeof routeOf>;

  async function create(plan: DeploymentPlan): Promise<void> {
    service = { getPlan: vi.fn().mockResolvedValue(plan), abandonPlan: vi.fn() };
    route = routeOf(plan.id);
    await TestBed.configureTestingModule({
      imports: [DeploymentDetail],
      providers: [
        provideRouter([]),
        { provide: DeploymentService, useValue: service },
        { provide: ActivatedRoute, useValue: route },
      ],
    }).compileComponents();
    fixture = TestBed.createComponent(DeploymentDetail);
    fixture.detectChanges();
    await vi.waitFor(() => expect(fixture.componentInstance.loading()).toBe(false));
    fixture.detectChanges();
  }

  it('shows native installation and recovery guidance on a failed Mac', async () => {
    const step = makeStep({
      kind: 'worker', native_mlx: true, status: 'failed', failure: 'rollback_failed',
      events: [{ at: NOW, phase: 'swapping', note: 'Installing the MLX worker.' }],
    });
    await create(makePlan({ status: 'failed', step_details: [step] }));
    const page = fixture.nativeElement as HTMLElement;
    expect(page.textContent).toContain('MLX worker');
    expect(page.textContent).toContain('logs/update.log');
    expect(page.querySelector('.timeline__title')?.textContent).toContain('Install');
    expect(page.querySelector('[role="img"]')?.getAttribute('aria-label')).toContain('Install');
    expect(phaseStates({ ...step, failure: 'drain_failed' })).toEqual(['done', 'failed', 'pending', 'pending']);
  });

  it('shows the node events and the container log of a rolled-back deployment', async () => {
    await create(
      makePlan({
        status: 'rolled_back',
        reason: 'verify failed on dev-core',
        step_details: [
          makeStep({ status: 'rolled_back', failure: 'verify_failed', failure_logs: 'health check failed' }),
        ],
      }),
    );
    const text = (fixture.nativeElement as HTMLElement).textContent ?? '';
    expect(text).toContain('Deployment #7');
    expect(text).toContain('The deployment was rolled back');
    expect(text).toContain('Node events');
    expect(text).toContain('pulled the images');
    expect(text).toContain('Container log');
    expect(text).toContain('health check failed');
  });

  it('shows on a waiting node why its early download failed', async () => {
    await create(
      makePlan({ id: 'run', status: 'running', finished_at: null, step_details: [failedEarlyDownload()] }),
    );
    const text = (fixture.nativeElement as HTMLElement).textContent ?? '';
    expect(text).toContain('early download failed');
    expect(text).toContain('manifest unknown');
    expect(text).toContain('The node tries the download again when it starts.');
  });

  it('abandons a running deployment after asking', async () => {
    await create(makePlan({ id: 'run', status: 'running', finished_at: null, step_details: [makeStep()] }));
    const component = fixture.componentInstance;
    component.askAbandon();
    expect(component.abandonOpen()).toBe(true);
    service['abandonPlan'].mockResolvedValue(makePlan({ status: 'failed' }));

    await component.confirmAbandon();

    expect(service['abandonPlan']).toHaveBeenCalledWith('run');
    expect(component.abandonOpen()).toBe(false);
  });

  it('says why a deployment could not be abandoned', async () => {
    await create(makePlan({ id: 'run', status: 'running', finished_at: null, step_details: [makeStep()] }));
    const component = fixture.componentInstance;
    service['abandonPlan'].mockRejectedValue(new Error('no'));
    component.askAbandon();
    await component.confirmAbandon();
    expect(component.abandonError()).not.toBeNull();
    component.closeAbandon();
    expect(component.abandonOpen()).toBe(false);
  });

  it('copies the container log', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    try {
      await create(
        makePlan({
          status: 'failed',
          step_details: [makeStep({ status: 'failed', failure: 'swap_failed', failure_logs: 'port in use' })],
        }),
      );
      const button = fixture.nativeElement.querySelector('button.btn-copy') as HTMLButtonElement;
      button.click();
      await fixture.whenStable();
      expect(writeText).toHaveBeenCalledWith('port in use');
      expect(button.textContent).toContain('Copied');
      writeText.mockRejectedValueOnce(new Error('denied'));
      button.click();
      await fixture.whenStable();
      expect(button.textContent).toContain('Copy failed');
    } finally {
      Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
    }
  });

  it('copies nothing when the deployment has no log', async () => {
    await create(makePlan({ step_details: [makeStep()] }));
    expect(fixture.nativeElement.querySelector('button.btn-copy')).toBeNull();
  });

  it('says how long a deployment took, in seconds, minutes or hours', async () => {
    await create(makePlan({ created_at: '2026-11-07T09:00:00.000Z', finished_at: '2026-11-07T09:00:42.000Z', step_details: [] }));
    expect(fixture.componentInstance.duration()).toBe('42s');
    fixture.componentInstance.plan.set(makePlan({ finished_at: '2026-11-07T09:06:12.000Z' }));
    expect(fixture.componentInstance.duration()).toBe('6m 12s');
    fixture.componentInstance.plan.set(makePlan({ finished_at: '2026-11-07T12:04:00.000Z' }));
    expect(fixture.componentInstance.duration()).toBe('3h 4m');
  });

  it('counts the time of a running deployment up', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
    try {
      vi.setSystemTime(new Date('2026-11-07T09:05:00.000Z'));
      await create(makePlan({ status: 'running', finished_at: null, step_details: [] }));
      expect(fixture.componentInstance.duration()).toBe('5m 0s');
      vi.advanceTimersByTime(3000);
      expect(fixture.componentInstance.duration()).toBe('5m 3s');
    } finally {
      vi.useRealTimers();
    }
  });

  it('shows why the deployment could not be loaded', async () => {
    service = { getPlan: vi.fn().mockRejectedValue(new Error('gone')), abandonPlan: vi.fn() };
    await TestBed.configureTestingModule({
      imports: [DeploymentDetail],
      providers: [
        provideRouter([]),
        { provide: DeploymentService, useValue: service },
        { provide: ActivatedRoute, useValue: routeOf('x') },
      ],
    }).compileComponents();
    fixture = TestBed.createComponent(DeploymentDetail);
    fixture.detectChanges();
    await vi.waitFor(() => expect(fixture.componentInstance.loading()).toBe(false));
    expect(fixture.componentInstance.loadError()).not.toBeNull();
  });

  it('leads back to the page Deployments', async () => {
    await create(makePlan({ step_details: [makeStep()] }));
    const link = fixture.nativeElement.querySelector('a.lg-breadcrumb') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe('/deployments');
  });

  it('loads the other deployment when a link changes the id while the page stays open', async () => {
    const first = makePlan({ id: 'plan-9', number: 9, step_details: [makeStep()] });
    const second = makePlan({ id: 'plan-10', number: 10, step_details: [makeStep()] });
    await create(first);
    expect(fixture.nativeElement.textContent).toContain('Deployment #9');
    service['getPlan'].mockResolvedValue(second);

    route.goTo('plan-10');
    await vi.waitFor(() => expect(fixture.componentInstance.plan()?.number).toBe(10));
    fixture.detectChanges();

    expect(service['getPlan']).toHaveBeenLastCalledWith('plan-10');
    expect(fixture.nativeElement.textContent).toContain('Deployment #10');
  });

  it('drops the answer for a deployment that the page no longer shows', async () => {
    const first = makePlan({ id: 'plan-9', number: 9, step_details: [makeStep()] });
    const second = makePlan({ id: 'plan-10', number: 10, step_details: [makeStep()] });
    await create(first);
    let answerLate!: (plan: DeploymentPlan) => void;
    service['getPlan'].mockReturnValueOnce(new Promise<DeploymentPlan>((resolve) => (answerLate = resolve)));
    service['getPlan'].mockResolvedValue(second);

    route.goTo('plan-11');
    route.goTo('plan-10');
    await vi.waitFor(() => expect(fixture.componentInstance.plan()?.number).toBe(10));
    answerLate(first);
    await Promise.resolve();

    expect(fixture.componentInstance.plan()?.number).toBe(10);
  });

  it('says once who abandoned the deployment', async () => {
    await create(
      makePlan({
        status: 'failed',
        reason: 'Abandoned by Ada Admin.',
        abandoned_by: 'Ada Admin',
        step_details: [makeStep({ status: 'cancelled' })],
      }),
    );
    const text = (fixture.nativeElement as HTMLElement).textContent ?? '';
    expect(text.match(/Abandoned by Ada Admin/g)).toHaveLength(1);
  });

  it('names who abandoned the deployment when there is no reason', async () => {
    await create(makePlan({ status: 'failed', reason: null, abandoned_by: 'Ada Admin', step_details: [makeStep()] }));
    expect((fixture.nativeElement as HTMLElement).textContent).toContain('Abandoned by Ada Admin.');
  });

  it('has no log panel and no abandon button for a deployment that succeeded', async () => {
    await create(makePlan({ step_details: [makeStep()] }));
    const text = (fixture.nativeElement as HTMLElement).textContent ?? '';
    expect(text).not.toContain('Container log');
    expect(text).not.toContain('Abandon deployment');
  });
});

describe('phaseStates', () => {
  it('marks the segments before the running phase as done', () => {
    expect(phaseStates({ status: 'running', phase: 'swapping', failure: null })).toEqual([
      'done',
      'done',
      'active',
      'pending',
    ]);
  });

  it('marks the segment of a failure', () => {
    expect(phaseStates({ status: 'failed', phase: 'pulling', failure: 'swap_failed' })).toEqual([
      'done',
      'done',
      'failed',
      'pending',
    ]);
  });

  it('marks every segment of a node that ended well as done', () => {
    expect(phaseStates({ status: 'succeeded', phase: 'done', failure: null })).toEqual(['done', 'done', 'done', 'done']);
  });
});

describe('shortTag', () => {
  it('cuts a commit hash and leaves other tags as they are', () => {
    expect(shortTag(MAIN_SHA)).toBe('b15c83c');
    expect(shortTag(`pr-263-${PR_SHA}`)).toBe('pr-263-fdbf646');
    expect(shortTag('1.0.2')).toBe('1.0.2');
    expect(shortTag('latest')).toBe('latest');
  });
});

describe('stepStatusText', () => {
  it('cuts the drain message to the number of requests that are left', () => {
    const step = makeStep({
      status: 'running',
      events: [
        {
          at: NOW,
          phase: 'draining',
          note: 'waiting for the node to drain: 128 request(s) (100 tracked by the orchestrator, 28 on the worker) running',
        },
      ],
    });
    expect(stepStatusText(step, 'pr-93')).toBe('Waiting for the node to drain:\n128 request(s)');
  });

  it('keeps other messages as they are', () => {
    const step = makeStep({ status: 'running', events: [{ at: NOW, phase: 'pulling', note: 'pulled the images' }] });
    expect(stepStatusText(step, 'pr-93')).toBe('pulled the images');
  });
});
