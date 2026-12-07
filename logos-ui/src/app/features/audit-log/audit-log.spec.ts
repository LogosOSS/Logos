import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap, provideRouter, Router } from '@angular/router';
import { BehaviorSubject } from 'rxjs';
import { AuditLog } from './audit-log';
import { AuditLogService } from '../../core/services/audit-log.service';
import {
  AuditEvent, AuditPage, DeploymentAuditEvent, DeploymentRecord, LOCAL_SOURCE, PeerSource, PermissionAuditEvent,
} from '../../shared/models/audit-log.model';
import { PlanStatus } from '../../shared/models/deployment.model';
import { routes } from '../../app.routes';
import { MENU_ITEMS } from '../../shared/constants/nav-items';
import { roleGuard } from '../../core/auth/guards/role.guard';
import { AuthService } from '../../core/auth/services/auth.service';

const SHA = 'b15c83c4bfde4bc9188e32afdb1b706e56f526e0';
const THIS_HOST = 'logos-docs.example.org';
const DEV = 'logos-dev.example.org';
const TEST = 'logos-test.example.org';

function change(id: number): PermissionAuditEvent {
  return { type: 'permission', occurred_at: '2026-11-12T10:00:00Z', source: LOCAL_SOURCE,
    actor: { user_id: 8, name: 'Tobias Wasner', role: 'logos_admin' },
    permission: { id, team_id: 42, team_name: 'Retired team', api_key_id: 9, scope_type: 'api_key', scope_id: 9,
      scope_name: 'Retired key', target_type: 'model', target_id: 3, target_name: 'example-model',
      action: 'revoke', cause: 'cascade' } };
}

function deployment(number: number, status: PlanStatus = 'succeeded', overrides: Partial<DeploymentRecord> = {},
  source = LOCAL_SOURCE): DeploymentAuditEvent {
  return { type: 'deployment', occurred_at: '2026-12-03T09:00:00Z', source,
    actor: { user_id: 8, name: 'Tobias Wasner', role: null },
    deployment: { id: `plan-${number}`, number, tag: SHA, commit: SHA, build: { kind: 'main', pull_request: null },
      status, environment: THIS_HOST, environment_name: null, failure: null, failed_deployer: null, failure_message: null,
      abandoned_by: null, finished_at: status === 'running' ? null : '2026-12-03T09:05:00Z', link: null,
      ...overrides } };
}

function peer(id: string, overrides: Partial<PeerSource> = {}): PeerSource {
  return { id, name: null, configured: true, last_attempt_at: '2026-12-03T09:10:00Z',
    last_success_at: '2026-12-03T09:10:00Z', last_error: null, ...overrides };
}

function page(events: AuditEvent[], next: string | null = null): AuditPage {
  return { events, next_cursor: next };
}

describe('AuditLog', () => {
  let list: ReturnType<typeof vi.fn>;
  let sources: ReturnType<typeof vi.fn>;
  let params: BehaviorSubject<ReturnType<typeof convertToParamMap>>;
  let navigate: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    list = vi.fn().mockResolvedValue(page([]));
    sources = vi.fn().mockResolvedValue({ name: null, peers: [] });
    params = new BehaviorSubject(convertToParamMap({}));
    TestBed.configureTestingModule({ imports: [AuditLog], providers: [
      provideRouter([]),
      { provide: AuditLogService, useValue: { list, sources } },
      { provide: ActivatedRoute, useValue: { queryParamMap: params } },
    ] });
    navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(false);
  });

  async function create() {
    const fixture = TestBed.createComponent(AuditLog);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it('opens team links with their filter and retains deleted names in the rendered history', async () => {
    params.next(convertToParamMap({ team_id: '42' }));
    list.mockResolvedValue(page([change(1)]));
    const fixture = await create();
    expect(list).toHaveBeenCalledWith({ team_id: 42 }, undefined, 25);
    const text = fixture.nativeElement.textContent;
    expect(text).toContain('Retired team');
    expect(text).toContain('Retired key');
    expect(text).toContain('Cascade');
    expect(text).toContain('Revoked');
    expect(text).toContain('Tobias Wasner');
  });

  it('shows the name of a user who is gone as an ID, and a change of Logos itself as the system', async () => {
    const gone = change(1);
    gone.actor = { user_id: 77, name: null, role: 'app_admin' };
    const system = change(2);
    system.actor = { user_id: null, name: null, role: 'system' };
    list.mockResolvedValue(page([gone, system]));
    const text = (await create()).nativeElement.textContent;
    expect(text).toContain('User #77');
    expect(text).toContain('System');
  });

  it('shows an alias target by its name without offering a model or provider filter', async () => {
    const alias = change(2);
    alias.permission = { ...alias.permission, target_type: 'alias', target_id: 5, target_name: 'local-best' };
    list.mockResolvedValue(page([alias]));
    const fixture = await create();
    const target = fixture.nativeElement.querySelector('[data-label="What"]') as HTMLElement;
    expect(target.querySelector('.alias-target')?.textContent).toBe('local-best');
    expect(target.textContent).toContain('Alias #5');
    expect(target.querySelector('button')).toBeNull();
  });

  describe('a deployment', () => {
    it('shows who started it, where, which commit and how it ended, and links to it', async () => {
      list.mockResolvedValue(page([deployment(12, 'failed', {
        failure: 'pull_failed', failed_deployer: 'worker-a', failure_message: 'no space left on device' })]));
      const fixture = await create();
      const text = fixture.nativeElement.textContent;
      expect(text).toContain('Deployment #12');
      expect(text).toContain(THIS_HOST);
      expect(text).toContain('b15c83c');
      expect(text).not.toContain(SHA);
      expect(text).toContain('Tobias Wasner');
      expect(text).toContain('Failed');
      expect(text).toContain('Image pull failed · worker-a');
      expect(text).toContain('no space left on device');
      // The actor of a deployment started it, and the host is a column: neither needs a line of its own.
      expect(text).not.toContain('Started it');
      expect(text).not.toContain('Environment');
      expect(fixture.nativeElement.querySelector('a[href="/deployments/plan-12"]')).not.toBeNull();
      expect(fixture.nativeElement.querySelector('.tag-chip').getAttribute('title')).toBe(SHA);
    });

    it('puts the status, what failed and where, and what the deployer said one under the other', async () => {
      const said = 'swap failed: container exited with code 1 while the new image started up on the host';
      list.mockResolvedValue(page([deployment(5, 'rolled_back', {
        failure: 'verify_failed', failed_deployer: 'worker-b', failure_message: said })]));
      const fixture = await create();
      const outcome = fixture.nativeElement.querySelector('.outcome') as HTMLElement;
      expect(Array.from(outcome.children).map(child => child.textContent?.trim()))
        .toEqual(['Rolled back', 'Verification failed · worker-b', said]);
      // The cell cuts a long message to two lines: the whole text stays at hand.
      expect((outcome.querySelector('.outcome-message') as HTMLElement).title).toBe(said);
    });

    it('has no outcome yet while it runs: the pill is grey and does not say Running', async () => {
      list.mockResolvedValue(page([deployment(6, 'running')]));
      const fixture = await create();
      const pill = fixture.nativeElement.querySelector('.outcome .pill') as HTMLElement;
      expect(pill.textContent?.trim()).toBe('No outcome yet');
      expect(pill.classList).toContain('pill--idle');
      expect(fixture.nativeElement.textContent).not.toContain('Running');
    });

    it('shows the name that the settings give this environment, with the host that the deployment recorded', async () => {
      list.mockResolvedValue(page([deployment(13, 'succeeded', { environment_name: 'Prod' })]));
      const where = (await create()).nativeElement.querySelector('[data-label="Where"]') as HTMLElement;
      expect(Array.from(where.children).map(child => child.textContent?.trim())).toEqual(['Prod', THIS_HOST]);
    });

    it('names the kind of failure alone when no deployer is known, and shows no line for a success', async () => {
      list.mockResolvedValue(page([
        deployment(2, 'failed', { failure: 'timed_out' }),
        deployment(1, 'succeeded'),
      ]));
      const fixture = await create();
      const outcomes = Array.from(fixture.nativeElement.querySelectorAll('.outcome')) as HTMLElement[];
      expect(outcomes.map(outcome => Array.from(outcome.children).map(child => child.textContent?.trim())))
        .toEqual([['Failed', 'Timed out'], ['Succeeded']]);
    });

    it('says who abandoned it', async () => {
      list.mockResolvedValue(page([deployment(4, 'failed', { abandoned_by: 'Casey Example' })]));
      const outcome = (await create()).nativeElement.querySelector('.outcome') as HTMLElement;
      expect(Array.from(outcome.children).map(child => child.textContent?.trim()))
        .toEqual(['Failed', 'Abandoned by Casey Example']);
    });

    it('says so when no host was recorded, and shows a release by its version', async () => {
      const old = deployment(3, 'succeeded', {
        environment: null, tag: '1.0.2', commit: null, build: { kind: 'release', pull_request: null } });
      list.mockResolvedValue(page([old]));
      const text = (await create()).nativeElement.textContent;
      expect(text).toContain('Not recorded');
      expect(text).toContain('1.0.2');
      expect(text).toContain('Release');
      expect(text).not.toContain('Environment not recorded');
      expect(text).not.toContain('Image tag');
    });

    const builds: [string, DeploymentRecord['build'], string, string | null][] = [
      ['a commit of main', { kind: 'main', pull_request: null }, SHA, 'Main'],
      ['a build of a pull request', { kind: 'pull_request', pull_request: 318 }, `pr-318-${SHA}`, 'PR #318'],
      ['a pull request that the tag does not name', { kind: 'pull_request', pull_request: null }, `pr-${SHA}`, 'Pull request'],
      ['a release', { kind: 'release', pull_request: null }, '1.0.2', 'Release'],
      ['a moving tag', { kind: 'moving', pull_request: null }, 'latest', 'Moving tag'],
      ['a tag of no known form', { kind: 'other', pull_request: null }, 'my-test-tag', null],
    ];
    for (const [name, build, tag, label] of builds) {
      it(`labels ${name} under the image tag`, async () => {
        list.mockResolvedValue(page([deployment(9, 'succeeded', { build, tag, commit: null })]));
        const cell = (await create()).nativeElement.querySelector('[data-label="What"]') as HTMLElement;
        expect(cell.querySelector('.meta')?.textContent?.trim() ?? null).toBe(label);
      });
    }
  });

  describe('a deployment of another environment', () => {
    const link = `https://${DEV}/deployments/remote-7`;

    it('opens its page in that environment in a new tab, and shows its name with its host', async () => {
      list.mockResolvedValue(page([deployment(7, 'succeeded',
        { id: 'remote-7', environment: DEV, environment_name: 'Dev', link }, DEV)]));
      const fixture = await create();
      const anchor = fixture.nativeElement.querySelector('a.action-badge') as HTMLAnchorElement;
      expect(anchor.getAttribute('href')).toBe(link);
      expect(anchor.getAttribute('target')).toBe('_blank');
      expect(anchor.getAttribute('rel')).toBe('noopener noreferrer');
      expect(anchor.getAttribute('aria-label')).toBe('Open deployment #7 of Dev in a new tab');
      expect(anchor.textContent).toContain('Deployment #7');
      const where = fixture.nativeElement.querySelector('[data-label="Where"]') as HTMLElement;
      expect(Array.from(where.children).map(child => child.textContent?.trim())).toEqual(['Dev', DEV]);
    });

    it('is not a link when the other environment has no page for it, and shows its host when it has no name', async () => {
      list.mockResolvedValue(page([deployment(8, 'succeeded', { environment: DEV, link: null }, DEV)]));
      const fixture = await create();
      expect(fixture.nativeElement.querySelector('a.action-badge')).toBeNull();
      expect(fixture.nativeElement.querySelector('span.action-badge.deployment')?.textContent).toContain('Deployment #8');
      const where = fixture.nativeElement.querySelector('[data-label="Where"]') as HTMLElement;
      expect(Array.from(where.children).map(child => child.textContent?.trim())).toEqual([DEV]);
    });

    it('is kept apart from a deployment of this environment with the same ID', async () => {
      const here = deployment(1, 'succeeded', { id: 'same' });
      const there = deployment(1, 'succeeded', { id: 'same', environment: DEV }, DEV);
      list.mockResolvedValue(page([here, there]));
      const fixture = await create();
      expect(fixture.componentInstance.eventKey(here)).not.toBe(fixture.componentInstance.eventKey(there));
      expect(fixture.nativeElement.querySelectorAll('.table-row')).toHaveLength(2);
    });
  });

  it('lists permission changes and deployments in the order that the server gave', async () => {
    list.mockResolvedValue(page([deployment(2), change(1), deployment(1)]));
    const fixture = await create();
    const rows = Array.from(fixture.nativeElement.querySelectorAll('.table-row')) as HTMLElement[];
    expect(rows.map(row => row.textContent?.includes('Deployment #') ? 'deployment' : 'permission'))
      .toEqual(['deployment', 'permission', 'deployment']);
  });

  it('follows the cursor that the server gave and returns to the page before', async () => {
    list.mockResolvedValueOnce(page(Array.from({ length: 25 }, (_, i) => change(100 - i)), 'cursor-2'));
    const fixture = await create();
    const log = fixture.componentInstance;
    expect(log.events()).toHaveLength(25);
    expect(log.hasMore()).toBe(true);
    list.mockResolvedValueOnce(page([change(75)]));
    log.next();
    await fixture.whenStable();
    expect(list).toHaveBeenLastCalledWith({}, 'cursor-2', 25);
    expect(log.pageIndex()).toBe(1);
    expect(log.hasMore()).toBe(false);
    log.previous();
    await fixture.whenStable();
    expect(list).toHaveBeenLastCalledWith({}, undefined, 25);
    expect(log.pageIndex()).toBe(0);
  });

  it('validates IDs and time ranges before sending a request', async () => {
    const log = (await create()).componentInstance;
    list.mockClear();
    log.draft.team_id = '-1';
    await log.applyFilters();
    expect(log.validationError()).toContain('positive');
    log.draft.team_id = '42';
    log.draft.from = '2026-11-13T10:00';
    log.draft.to = '2026-11-12T10:00';
    await log.applyFilters();
    expect(log.validationError()).toContain('after');
    expect(list).not.toHaveBeenCalled();
  });

  it('converts local dates to ISO timestamps and resets paging on a filter change', async () => {
    const log = (await create()).componentInstance;
    log.draft.team_id = '42';
    log.draft.from = '2026-11-12T09:00';
    log.draft.to = '2026-11-12T10:00';
    await log.applyFilters();
    expect(list).toHaveBeenLastCalledWith({ team_id: 42,
      from: new Date('2026-11-12T09:00').toISOString(), to: new Date('2026-11-12T10:00').toISOString() }, undefined, 25);
    expect(navigate).toHaveBeenCalled();
    expect(log.pageIndex()).toBe(0);
  });

  it('discards an earlier response after the filters change', async () => {
    let resolveOld!: (result: AuditPage) => void;
    list.mockReturnValueOnce(new Promise<AuditPage>(resolve => { resolveOld = resolve; }));
    const fixture = TestBed.createComponent(AuditLog);
    list.mockResolvedValueOnce(page([change(2)]));
    params.next(convertToParamMap({ team_id: '42' }));
    await fixture.whenStable();
    resolveOld(page([change(1)]));
    await fixture.whenStable();
    expect(fixture.componentInstance.events().map(event => (event as PermissionAuditEvent).permission.id)).toEqual([2]);
  });

  it('shows a retryable error rather than claiming the history is empty', async () => {
    list.mockRejectedValueOnce(new Error('offline'));
    const fixture = await create();
    expect(fixture.nativeElement.textContent).toContain('Could not load the audit log');
    expect(fixture.nativeElement.textContent).not.toContain('No events match');
    list.mockResolvedValueOnce(page([change(4)]));
    fixture.componentInstance.retry();
    await fixture.whenStable();
    expect(fixture.componentInstance.error()).toBe('');
    expect(fixture.componentInstance.events()).toHaveLength(1);
  });

  it('does not page through the previous team after a failed filter change', async () => {
    params.next(convertToParamMap({ team_id: '1' }));
    list.mockResolvedValueOnce(page(Array.from({ length: 25 }, (_, i) => change(100 - i)), 'cursor-2'));
    const fixture = await create();
    const log = fixture.componentInstance;
    list.mockResolvedValueOnce(page(Array.from({ length: 25 }, (_, i) => change(74 - i)), 'cursor-3'));
    log.next();
    await fixture.whenStable();
    expect(log.pageIndex()).toBe(1);

    list.mockRejectedValueOnce(new Error('offline'));
    log.draft.team_id = '2';
    await log.applyFilters();
    fixture.detectChanges();
    expect(log.error()).not.toBe('');

    const buttons = Array.from(fixture.nativeElement.querySelectorAll('button')) as HTMLButtonElement[];
    const newer = buttons.find(b => b.textContent?.trim() === 'Newer')!;
    const older = buttons.find(b => b.textContent?.trim() === 'Older')!;
    expect(newer.disabled).toBe(true);
    expect(older.disabled).toBe(true);

    list.mockClear();
    log.previous();
    log.next();
    await fixture.whenStable();
    expect(list).not.toHaveBeenCalled();

    list.mockResolvedValueOnce(page([change(5)]));
    log.retry();
    await fixture.whenStable();
    expect(list).toHaveBeenLastCalledWith({ team_id: 2 }, undefined, 25);
    expect(log.error()).toBe('');
  });

  it('clears target filters when following a different kind of target', async () => {
    const fixture = await create();
    const log = fixture.componentInstance;
    log.draft.model_id = '3';
    log.filterBy('provider_id', 7);
    await fixture.whenStable();
    expect(list).toHaveBeenLastCalledWith({ provider_id: 7 }, undefined, 25);
    log.reset();
    await fixture.whenStable();
    expect(list).toHaveBeenLastCalledWith({}, undefined, 25);
  });

  describe('the kind of event', () => {
    it('reads it from the address and ignores one that does not exist', async () => {
      params.next(convertToParamMap({ type: 'deployment' }));
      const log = (await create()).componentInstance;
      expect(list).toHaveBeenLastCalledWith({ type: 'deployment' }, undefined, 25);
      expect(log.draft.type).toBe('deployment');
      params.next(convertToParamMap({ type: 'settings' }));
      await Promise.resolve();
      expect(list).toHaveBeenLastCalledWith({}, undefined, 25);
      expect(log.draft.type).toBe('');
    });

    it('is applied at once when a button is pressed, and is kept in the address', async () => {
      const log = (await create()).componentInstance;
      log.setType('permission');
      await Promise.resolve();
      expect(navigate).toHaveBeenLastCalledWith([], expect.objectContaining({ queryParams: { type: 'permission' } }));
      await Promise.resolve();
      expect(list).toHaveBeenLastCalledWith({ type: 'permission' }, undefined, 25);
    });

    it('turns the ID filters off for deployments, which have no team, key, model or provider', async () => {
      const fixture = await create();
      const log = fixture.componentInstance;
      log.draft.team_id = '42';
      log.setType('deployment');
      await fixture.whenStable();
      fixture.detectChanges();
      expect(list).toHaveBeenLastCalledWith({ type: 'deployment' }, undefined, 25);
      await fixture.whenStable();
      const inputs = Array.from(fixture.nativeElement.querySelectorAll('input[inputmode="numeric"]')) as HTMLInputElement[];
      expect(inputs).toHaveLength(4);
      expect(inputs.every(input => input.disabled)).toBe(true);
      expect(fixture.nativeElement.querySelector('.filter-hint').textContent).toContain('off for deployments');
      // An ID that nobody can see does not stop the filter, but comes back when the permission changes are shown again.
      expect(log.validationError()).toBe('');
      log.setType('permission');
      await fixture.whenStable();
      expect(list).toHaveBeenLastCalledWith({ type: 'permission', team_id: 42 }, undefined, 25);
    });
  });

  describe('the source', () => {
    const chips = (fixture: { nativeElement: HTMLElement }) =>
      Array.from(fixture.nativeElement.querySelectorAll('[aria-label="Source"] .type-chip')) as HTMLButtonElement[];

    it('has no filter and no list of other environments when this environment reads none', async () => {
      const fixture = await create();
      const text = fixture.nativeElement.textContent;
      expect(sources).toHaveBeenCalledTimes(1);
      expect(fixture.nativeElement.querySelector('[aria-label="Source"]')).toBeNull();
      expect(text).not.toContain('Other environments');
      expect(text).not.toContain('Deployments of other environments');
    });

    it('offers all environments, this one and each other one by its name, and says how the last read of each went', async () => {
      sources.mockResolvedValue({ name: 'Prod', peers: [
        peer(DEV, { name: 'Dev' }),
        peer(TEST, { last_success_at: null, last_error: 'The other environment refused the token (401/403).' }),
        peer('logos-old.example.org', { configured: false }),
      ] });
      const fixture = await create();
      // Without a name in the settings, an environment is shown by its host name.
      expect(chips(fixture).map(chip => chip.textContent?.trim()))
        .toEqual(['All environments', 'Prod', 'Dev', TEST, 'logos-old.example.org']);
      expect(chips(fixture).map(chip => chip.getAttribute('aria-pressed')))
        .toEqual(['true', 'false', 'false', 'false', 'false']);
      const status = fixture.nativeElement.querySelector('.peer-status') as HTMLElement;
      const rows = Array.from(status.querySelectorAll('li')) as HTMLElement[];
      expect(rows).toHaveLength(3);
      expect(rows.map(row => row.querySelector('.environment')?.textContent?.trim()))
        .toEqual(['Dev', TEST, 'logos-old.example.org']);
      // A name comes with its host: the host is what a failed read is about.
      expect(rows[0].textContent).toContain(DEV);
      expect(rows[0].textContent).toContain('Last read');
      expect(rows[1].textContent).toContain('Not read yet');
      expect(rows[1].querySelector('.peer-error')?.textContent).toContain('The other environment refused the token (401/403).');
      expect(rows[2].textContent).toContain('No longer set');
      expect(rows[0].textContent).not.toContain('No longer set');
      expect(fixture.nativeElement.textContent).toContain('Deployments of other environments are copies');
    });

    it('is applied at once when a chip is pressed, and is kept in the address', async () => {
      sources.mockResolvedValue({ name: null, peers: [peer(DEV)] });
      const fixture = await create();
      const log = fixture.componentInstance;
      expect(chips(fixture)[1].textContent?.trim()).toBe('This environment');
      chips(fixture)[2].click();
      await fixture.whenStable();
      fixture.detectChanges();
      expect(navigate).toHaveBeenLastCalledWith([], expect.objectContaining({ queryParams: { source: DEV } }));
      expect(list).toHaveBeenLastCalledWith({ source: DEV }, undefined, 25);
      expect(log.draft.source).toBe(DEV);
      expect(chips(fixture).map(chip => chip.getAttribute('aria-pressed')))
        .toEqual(['false', 'false', 'true']);
      // The state of the reads goes stale while the page is open: a new first page asks for it again.
      expect(sources).toHaveBeenCalledTimes(2);
    });

    it('turns the ID filters off for another environment, which has no permission changes here, and not for this one', async () => {
      sources.mockResolvedValue({ name: null, peers: [peer(DEV)] });
      const fixture = await create();
      const log = fixture.componentInstance;
      const inputs = () => Array.from(fixture.nativeElement.querySelectorAll('input[inputmode="numeric"]')) as HTMLInputElement[];
      // The form applies `disabled` to an input a moment after the page was drawn.
      const settle = async () => { await fixture.whenStable(); fixture.detectChanges(); await fixture.whenStable(); };
      log.draft.team_id = '42';
      log.setSource(DEV);
      await settle();
      expect(list).toHaveBeenLastCalledWith({ source: DEV }, undefined, 25);
      expect(inputs()).toHaveLength(4);
      expect(inputs().every(input => input.disabled)).toBe(true);
      expect(fixture.nativeElement.querySelector('.filter-hint').textContent).toContain('Another environment has no permission changes');
      log.setSource(LOCAL_SOURCE);
      await settle();
      expect(list).toHaveBeenLastCalledWith({ source: LOCAL_SOURCE, team_id: 42 }, undefined, 25);
      expect(inputs().some(input => input.disabled)).toBe(false);
    });

    it('reads it from the address, and ignores a blank one or one that is too long', async () => {
      params.next(convertToParamMap({ source: DEV }));
      const log = (await create()).componentInstance;
      expect(list).toHaveBeenLastCalledWith({ source: DEV }, undefined, 25);
      expect(log.draft.source).toBe(DEV);
      for (const bad of ['   ', 'x'.repeat(256)]) {
        params.next(convertToParamMap({ source: bad }));
        await Promise.resolve();
        expect(list).toHaveBeenLastCalledWith({}, undefined, 25);
        expect(log.draft.source).toBe('');
      }
    });

    it('is cleared with the other filters', async () => {
      const fixture = await create();
      const log = fixture.componentInstance;
      log.setSource(DEV);
      await fixture.whenStable();
      log.reset();
      await fixture.whenStable();
      expect(log.draft.source).toBe('');
      expect(list).toHaveBeenLastCalledWith({}, undefined, 25);
    });

    it('leaves the log as it is when the list of other environments cannot be read', async () => {
      sources.mockRejectedValue(new Error('offline'));
      list.mockResolvedValue(page([deployment(1)]));
      const fixture = await create();
      expect(fixture.componentInstance.events()).toHaveLength(1);
      expect(fixture.componentInstance.error()).toBe('');
      expect(fixture.nativeElement.querySelector('[aria-label="Source"]')).toBeNull();
    });
  });
});

describe('Audit log access', () => {
  // Found by path rather than position: public routes may precede the shell.
  const children = routes.flatMap(route => route.children ?? []);
  const auditRoute = children.find(route => route.path === 'audit-log')!;
  it('exposes navigation and the route only to Logos admins', () => {
    expect(MENU_ITEMS.find(item => item.path === '/audit-log')?.roles).toEqual(['logos_admin']);
    expect(MENU_ITEMS.find(item => item.path === '/audit-log')?.label).toBe('Audit Log');
    expect(auditRoute.data?.['roles']).toEqual(['logos_admin']);
    expect(auditRoute.canActivate).toContain(roleGuard);
  });
  it('keeps the address of the old page working with its filters', async () => {
    // The real redirect entry of the application, with a stand-in for the page it leads to.
    const old = children.find(route => route.path === 'permission-audit-log')!;
    TestBed.configureTestingModule({ providers: [provideRouter([old, { path: 'audit-log', children: [] }])] });
    const router = TestBed.inject(Router);
    await router.navigateByUrl('/permission-audit-log?team_id=7&type=permission');
    const url = router.parseUrl(router.url);
    expect(url.root.children['primary'].segments.map(segment => segment.path)).toEqual(['audit-log']);
    expect(url.queryParams).toEqual({ team_id: '7', type: 'permission' });
    expect(MENU_ITEMS.some(item => item.path === '/permission-audit-log')).toBe(false);
  });
  for (const role of ['app_admin', 'app_developer', 'logos_admin']) {
    it(`enforces the route for ${role}`, () => {
      TestBed.configureTestingModule({ providers: [
        { provide: AuthService, useValue: { status: signal('authenticated'), role: signal(role) } },
        { provide: Router, useValue: { parseUrl: (url: string) => url } },
      ] });
      const result = TestBed.runInInjectionContext(() => roleGuard({ data: auditRoute.data } as never, {} as never));
      expect(result === true).toBe(role === 'logos_admin');
    });
  }
});
