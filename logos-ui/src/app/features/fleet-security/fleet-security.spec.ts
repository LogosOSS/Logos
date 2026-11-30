import { TestBed, ComponentFixture } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { provideHttpClientTesting, HttpTestingController } from '@angular/common/http/testing';
import { provideRouter } from '@angular/router';
import { FleetSecurity } from './fleet-security';
import { routes } from '../../app.routes';
import { roleGuard } from '../../core/auth/guards/role.guard';

const OVERVIEW = '/api/agent/security/fleet';
const counts = (c: Partial<Record<string, number>> = {}) =>
  ({ urgent: 0, unconfirmed: 0, relevant: 0, low: 0, not_relevant: 0, pending: 0, ...c });
const host = (key: string, cls: string, extra: Record<string, unknown> = {}) => ({
  key, display_name: key.split('.')[0], kind: 'vm', groups: { cluster: 'cluster-a' }, coverage: 'ok',
  coverage_reason: null, class: cls, fully_scanned: true, packages_scan: null, counts: counts(),
  containers: [{ name: 'web-nginx-1', image_id: 'sha256:ab12', image_ref: 'nginx:1.27', image_status: 'scanned' }],
  ...extra,
});
const overview = () => ({
  counts: { critical: 2, relevant: 1, clean: 1, unknown: 1, pending: 4 },
  hosts: [
    host('zeta.example.org', 'critical', { counts: counts({ urgent: 2, unconfirmed: 1 }) }),
    host('alpha.example.org', 'critical', { counts: counts({ unconfirmed: 1, pending: 1 }) }),
    host('rel01.example.org', 'relevant', { counts: counts({ relevant: 1 }) }),
    host('clean01.example.org', 'clean'),
    host('stale01.example.org', 'unknown', { coverage: 'stale', coverage_reason: 'last pull 3 days ago' }),
  ],
  gaps: [], removed: [],
});
const finding = (extra: Record<string, unknown> = {}) => ({
  subject_kind: 'image', subject_key: 'sha256:ab12', containers: ['web-nginx-1'], target: 'nginx:1.27 (debian 12.8)',
  advisory_id: 'CVE-2026-1234', title: 'HTTP/2 request smuggling', package: 'nginx', installed_version: '1.27.0',
  fixed_version: '1.27.3', severity: 'CRITICAL', known_exploited: false, scanned_at: '2026-11-30T10:00:00Z',
  effective_rating: 'unconfirmed', rated: true, pending: false, assessment_id: 7, status: 'rated',
  rationale: 'nginx 1.27.0 is affected when HTTP/2 is enabled on a listener.',
  recommended_action: 'Upgrade nginx to 1.27.3 or disable http2.',
  questions: [{ question: 'Is http2 enabled in any nginx listen directive?', hosts: ['zeta.example.org'] }],
  affected_hosts: ['zeta.example.org'], answers: [], override: null, session_id: 42,
  ...extra,
});
const detail = (findings: unknown[] = [finding()]) => {
  const h = host('zeta.example.org', 'critical', { counts: counts({ urgent: 2, unconfirmed: 1 }) });
  delete (h as Record<string, unknown>)['containers'];
  return {
    host: { ...h, inventory_ref: null, os: { id: 'debian', version_id: '12' }, kernel: '6.1.0', docker: null,
      observed_at: '2026-11-30T11:00:00Z', removed_at: null, updated_at: '2026-11-30T11:00:00Z', packages_scanned_at: null },
    containers: [{ name: 'web-nginx-1', image_id: 'sha256:ab12', image_ref: 'nginx:1.27', image_status: 'scanned',
      compose_project: 'web', compose_service: 'nginx', repo_digests: [], image: { gap_reason: null, repositories: ['nginx'],
        scanned_at: null, findings_scanned_at: '2026-11-30T10:00:00Z', repository_id: null } }],
    findings,
  };
};

describe('Fleet security page', () => {
  let fixture: ComponentFixture<FleetSecurity>;
  let http: HttpTestingController;
  let el: HTMLElement;

  async function settle(): Promise<void> {
    for (let i = 0; i < 3; i++) { fixture.detectChanges(); await fixture.whenStable(); }
  }
  async function render(data: object = overview()): Promise<void> {
    TestBed.configureTestingModule({ imports: [FleetSecurity], providers: [provideRouter([]), provideHttpClient(), provideHttpClientTesting()] });
    fixture = TestBed.createComponent(FleetSecurity);
    http = TestBed.inject(HttpTestingController);
    el = fixture.nativeElement;
    fixture.detectChanges();
    http.expectOne(OVERVIEW).flush(data);
    await settle();
  }
  function hostToggle(key: string): HTMLButtonElement {
    const button = [...el.querySelectorAll<HTMLButtonElement>('button.host-toggle')].find(b => b.textContent?.includes(key));
    if (!button) throw new Error(`no toggle for ${key}`);
    return button;
  }
  async function openFinding(findings: unknown[] = [finding()]): Promise<void> {
    hostToggle('zeta.example.org').click();
    await settle();
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail(findings));
    await settle();
    el.querySelector<HTMLButtonElement>('button.finding-toggle')!.click();
    await settle();
  }
  async function type(field: HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement, value: string): Promise<void> {
    field.value = value;
    field.dispatchEvent(new Event(field instanceof HTMLSelectElement ? 'change' : 'input'));
    await settle();
  }

  afterEach(() => { http?.verify(); fixture?.destroy(); TestBed.resetTestingModule(); });

  it('restricts direct navigation to Logos Admin', () => {
    const route = routes.flatMap(r => r.children ?? []).find(r => r.path === 'agents/security/fleet');
    expect(route?.title).toBe('Fleet security · Logos');
    expect(route?.data?.['roles']).toEqual(['logos_admin']);
    expect(route?.canActivate).toContain(roleGuard);
  });

  it('lists critical hosts first in server order and collapses the rest', async () => {
    await render();
    const critical = el.querySelector('.class-critical')!;
    const keys = [...critical.querySelectorAll('.host-key')].map(k => k.textContent?.trim());
    expect(keys).toEqual(['zeta.example.org', 'alpha.example.org']);
    expect(critical.tagName).not.toBe('DETAILS');
    expect(critical.textContent).toContain('2 urgent');
    expect(critical.textContent).toContain('3 critical findings');
    for (const cls of ['relevant', 'clean', 'unknown']) {
      const details = el.querySelector<HTMLDetailsElement>(`details.class-${cls}`)!;
      expect(details).toBeTruthy();
      expect(details.open).toBe(false);
      expect(details.querySelector('summary')!.textContent).toContain('(1)');
    }
    const metrics = el.querySelector('.metrics')!.textContent!;
    expect(metrics).toContain('Critical hosts');
    expect(metrics).toContain('Pending');
    expect(metrics).toContain('4');
  });

  it('shows unknown hosts separately from clean ones', async () => {
    await render();
    const unknown = el.querySelector('details.class-unknown')!;
    const clean = el.querySelector('details.class-clean')!;
    expect(unknown.textContent).toContain('stale01.example.org');
    expect(unknown.textContent).toContain('stale: last pull 3 days ago');
    expect(clean.textContent).toContain('clean01.example.org');
    expect(clean.textContent).not.toContain('stale01.example.org');
  });

  it("loads a host's findings on expand", async () => {
    await render();
    http.expectNone(`${OVERVIEW}/hosts/zeta.example.org`);
    const toggle = hostToggle('zeta.example.org');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    toggle.click();
    await settle();
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(el.querySelector('[role="status"]')?.textContent).toContain('Loading');
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail([
      finding(),
      finding({ advisory_id: 'CVE-2026-2222', package: 'libxml2', installed_version: '2.9.14', fixed_version: null,
        severity: 'HIGH', effective_rating: null, rated: false, pending: true, assessment_id: 8 }),
      finding({ advisory_id: 'CVE-2026-3333', package: 'zlib', severity: 'MEDIUM', effective_rating: null, rated: false,
        pending: false, assessment_id: null }),
    ]));
    await settle();
    const rows = [...el.querySelectorAll('tr.finding-row')].map(r => r.textContent!.replace(/\s+/g, ' '));
    expect(rows.length).toBe(3);
    expect(rows[0]).toContain('CVE-2026-1234');
    expect(rows[0]).toContain('1.27.0 → 1.27.3');
    expect(rows[0]).toContain('Unconfirmed');
    expect(rows[0]).toContain('Rated');
    expect(rows[1]).toContain('pending');
    expect(rows[2]).toContain('MEDIUM');
    expect(rows[2]).toContain('—');
  });

  it('submits an answer and reloads the host', async () => {
    await render();
    await openFinding();
    expect(el.textContent).toContain('Is http2 enabled in any nginx listen directive?');
    const session = el.querySelector<HTMLAnchorElement>('a.session-link')!;
    expect(session.getAttribute('href')).toBe('/agents?session=42');
    const textarea = el.querySelector<HTMLTextAreaElement>('textarea.answer-input')!;
    const submit = el.querySelector<HTMLButtonElement>('button.answer-submit')!;
    expect(submit.disabled).toBe(true);
    await type(textarea, '   too short answer      ');
    expect(submit.disabled).toBe(true);
    await type(textarea, '  No, every listener uses HTTP/1.1 only.  ');
    expect(submit.disabled).toBe(false);
    submit.click();
    await settle();
    const post = http.expectOne(`${OVERVIEW}/assessments/7/answers`);
    expect(post.request.method).toBe('POST');
    expect(post.request.body).toEqual({ question: 'Is http2 enabled in any nginx listen directive?',
      answer: 'No, every listener uses HTTP/1.1 only.' });
    post.flush({ ok: true });
    await settle();
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail([finding({ status: 'queued',
      answers: [{ question: 'Is http2 enabled in any nginx listen directive?', answer: 'No, every listener uses HTTP/1.1 only.',
        by: 'admin', at: '2026-11-30T12:00:00Z' }] })]));
    http.expectOne(OVERVIEW).flush(overview());
    await settle();
    expect(el.textContent).toContain('No, every listener uses HTTP/1.1 only.');
  });

  it('keeps override disabled until a reason of 20 characters', async () => {
    await render();
    await openFinding([finding({ override: { rating: 'low', reason: 'Only reachable from the admin network.', by: 'admin', at: '2026-11-30T12:00:00Z' } })]);
    const select = el.querySelector<HTMLSelectElement>('select.override-rating')!;
    const reason = el.querySelector<HTMLTextAreaElement>('textarea.override-reason')!;
    const submit = el.querySelector<HTMLButtonElement>('button.override-submit')!;
    expect(submit.disabled).toBe(true);
    await type(select, 'not_relevant');
    await type(reason, '                         ');
    expect(submit.disabled).toBe(true);
    await type(reason, 'Short reason');
    expect(submit.disabled).toBe(true);
    await type(reason, 'The http2 module is not compiled into this build.');
    expect(submit.disabled).toBe(false);
    submit.click();
    await settle();
    const post = http.expectOne(`${OVERVIEW}/assessments/7/override`);
    expect(post.request.body).toEqual({ rating: 'not_relevant', reason: 'The http2 module is not compiled into this build.' });
    post.flush({ detail: 'Assessment not found' }, { status: 404, statusText: 'Not Found' });
    await settle();
    expect(el.querySelector('[role="alert"]')?.textContent).toContain('Assessment not found');
    const remove = el.querySelector<HTMLButtonElement>('button.override-remove')!;
    expect(remove).toBeTruthy();
    remove.click();
    await settle();
    const del = http.expectOne(`${OVERVIEW}/assessments/7/override`);
    expect(del.request.method).toBe('DELETE');
    del.flush({ ok: true });
    await settle();
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail([finding()]));
    http.expectOne(OVERVIEW).flush(overview());
    await settle();
  });

  it('renders API text as text, not HTML', async () => {
    const hostile = '<img src="x" onerror="alert(1)"><b>bold</b>';
    const data = overview();
    data.hosts[4] = host('stale01.example.org', 'unknown', { coverage: 'failed', coverage_reason: hostile });
    await render(data);
    await openFinding([finding({ title: hostile, rationale: hostile, recommended_action: `act ${hostile}`,
      questions: [{ question: `ask ${hostile}`, hosts: [] }],
      answers: [{ question: 'q', answer: `answer ${hostile}`, by: 'admin', at: '2026-11-30T12:00:00Z' }],
      override: { rating: 'low', reason: `reason ${hostile}`, by: 'admin', at: '2026-11-30T12:00:00Z' } })]);
    expect(el.querySelector('img')).toBeNull();
    expect(el.querySelector('b')).toBeNull();
    expect(el.querySelector('details.class-unknown')!.textContent).toContain(`failed: ${hostile}`);
    for (const text of [hostile, `act ${hostile}`, `ask ${hostile}`, `answer ${hostile}`, `reason ${hostile}`]) {
      expect(el.textContent).toContain(text);
    }
  });
});
