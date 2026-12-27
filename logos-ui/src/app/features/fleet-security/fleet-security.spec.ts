import { TestBed, ComponentFixture } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { provideHttpClientTesting, HttpTestingController } from '@angular/common/http/testing';
import { provideRouter } from '@angular/router';
import { FleetSecurity } from './fleet-security';
import { routes } from '../../app.routes';
import { roleGuard } from '../../core/auth/guards/role.guard';

const OVERVIEW = '/api/agent/security/fleet';
const NOTES = `${OVERVIEW}/notes`;
const note = (extra: Record<string, unknown> = {}) => ({
  id: 3, host: null, group_name: null, group_value: null, compose_project: 'app', compose_service: 'db',
  image: null, fact: 'The database publishes no port; only the application connects.', created_by: 'admin',
  created_at: '2026-12-01T09:00:00Z', updated_by: 'admin', updated_at: '2026-12-01T09:00:00Z',
  hosts: ['zeta.example.org'], ...extra,
});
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
  async function render(data: object = overview(), notes: unknown[] = []): Promise<void> {
    TestBed.configureTestingModule({ imports: [FleetSecurity], providers: [provideRouter([]), provideHttpClient(), provideHttpClientTesting()] });
    fixture = TestBed.createComponent(FleetSecurity);
    http = TestBed.inject(HttpTestingController);
    el = fixture.nativeElement;
    fixture.detectChanges();
    http.expectOne(OVERVIEW).flush(data);
    http.expectOne(NOTES).flush(notes);
    await settle();
  }
  function hostToggle(key: string): HTMLButtonElement {
    const button = [...el.querySelectorAll<HTMLButtonElement>('button.host-toggle')].find(b => b.textContent?.includes(key));
    if (!button) throw new Error(`no toggle for ${key}`);
    return button;
  }
  /** Expands the operating system and every container of the expanded hosts. */
  async function openSources(): Promise<void> {
    el.querySelectorAll<HTMLButtonElement>('button.source-toggle[aria-expanded="false"]').forEach(b => b.click());
    await settle();
  }
  async function openFinding(findings: unknown[] = [finding()]): Promise<void> {
    hostToggle('zeta.example.org').click();
    await settle();
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail(findings));
    await settle();
    await openSources();
    el.querySelector<HTMLButtonElement>('button.finding-toggle')!.click();
    await settle();
  }
  async function type(field: HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement, value: string): Promise<void> {
    field.value = value;
    field.dispatchEvent(new Event(field instanceof HTMLSelectElement ? 'change' : 'input'));
    await settle();
  }

  afterEach(() => {
    http?.verify();
    fixture?.destroy();
    TestBed.resetTestingModule();
    Reflect.deleteProperty(navigator, 'clipboard');
  });

  it('names the configuration repository fleet sessions read', async () => {
    await render({ ...overview(), configuration_repository: { repo_slug: 'example-org/fleet-config', branch: 'main' },
      configuration_reason: null });
    expect(el.querySelector('.configuration')?.textContent?.trim())
      .toBe('Configuration repository: example-org/fleet-config (main)');
  });

  for (const [reason, text] of [
    ['no_ingest_team', 'No configuration repository: the security ingest team is not configured.'],
    ['no_link', 'No configuration repository: link one on the security ingest team.'],
    ['several_links', 'No configuration repository: the security ingest team links more than one repository.'],
    ['no_key', 'No configuration repository: its link on the security ingest team has no active deploy key.'],
  ]) {
    it(`says why there is no configuration repository (${reason})`, async () => {
      await render({ ...overview(), configuration_repository: null, configuration_reason: reason });
      expect(el.querySelector('.configuration')?.textContent?.trim()).toBe(text);
    });
  }

  it('restricts direct navigation to Logos Admin', () => {
    const route = routes.flatMap(r => r.children ?? []).find(r => r.path === 'agents/security');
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
      finding({ advisory_id: 'CVE-2026-4444', package: 'openssl', severity: 'HIGH', effective_rating: null, rated: false,
        pending: true, assessment_id: 9, status: 'failed' }),
    ]));
    await settle();
    await openSources();
    const rows = [...el.querySelectorAll('tr.finding-row')].map(r => r.textContent!.replace(/\s+/g, ' '));
    expect(rows.length).toBe(4);
    expect(rows[0]).toContain('CVE-2026-1234');
    expect(rows[0]).toContain('1.27.0 → 1.27.3');
    expect(rows[0]).toContain('Unconfirmed');
    expect(rows[0]).toContain('Rated');
    expect(rows[1]).toContain('pending');
    expect(rows[2]).toContain('MEDIUM');
    expect(rows[2]).toContain('—');
    expect(rows[3]).toContain('failed');
    expect(rows[3]).not.toContain('pending');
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
    const history = el.querySelector<HTMLButtonElement>('button.events-toggle')!;
    history.click();
    await settle();
    expect(history.getAttribute('aria-expanded')).toBe('true');
    http.expectOne(`${OVERVIEW}/assessments/7/events`)
      .flush({ detail: 'Assessment not found' }, { status: 404, statusText: 'Not Found' });
    await settle();
    expect(el.querySelector('.events-error[role="alert"]')?.textContent).toContain('Assessment not found');
  });

  it('says how many standing facts an analysis left out', async () => {
    await render();
    await openFinding();
    el.querySelector<HTMLButtonElement>('button.events-toggle')!.click();
    await settle();
    http.expectOne(`${OVERVIEW}/assessments/7/events`).flush([{ id: 1, status: 'analyzing', created_by: 'system',
      created_at: '2026-11-30T12:00:00Z', detail: { session_id: 4, omitted_notes: 2 } }]);
    await settle();
    expect(el.querySelector('.events')!.textContent).toContain('2 standing facts were left out to fit the analysis');
  });

  it('separates the container name, image reference and image ID', async () => {
    await render();
    await openFinding();
    const line = el.querySelectorAll('.source-main')[1].textContent!.replace(/\s+/g, ' ').trim();
    expect(line).toMatch(/^web-nginx-1 nginx:1\.27 \(sha256:ab12/);
  });

  it('lists the operating system first, then the containers, with findings shown only on expand', async () => {
    await render();
    hostToggle('zeta.example.org').click();
    await settle();
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail([
      finding(),
      finding({ subject_kind: 'host', subject_key: 'zeta.example.org', containers: [], advisory_id: 'CVE-2026-7777',
        package: 'openssl', severity: 'HIGH', effective_rating: null, rated: false, pending: true, assessment_id: 9 }),
    ]));
    await settle();
    const sources = () => [...el.querySelectorAll<HTMLButtonElement>('button.source-toggle')];
    expect(sources().map(b => b.querySelector('.source-name')!.textContent)).toEqual(['Host OS', 'web-nginx-1']);
    expect(sources()[0].textContent).toContain('1 pending · 1 finding');
    expect(sources()[1].textContent!.replace(/\s+/g, '')).toContain('1critical1unconfirmed·1finding');
    expect(el.querySelector('tr.finding-row')).toBeNull();
    sources()[0].click();
    await settle();
    expect([...el.querySelectorAll('tr.finding-row .finding-toggle')].map(b => b.textContent!.trim())).toEqual(['CVE-2026-7777']);
  });

  it('renders the findings of a source in pages of 100', async () => {
    await render();
    await openFinding(Array.from({ length: 250 }, (_, i) => finding({ advisory_id: `CVE-2026-${1000 + i}` })));
    const rows = () => el.querySelectorAll('tr.finding-row').length;
    expect(rows()).toBe(100);
    expect(el.querySelector('.more-rows')!.textContent).toContain('100 of 250 findings');
    el.querySelector<HTMLButtonElement>('button.rows-more')!.click();
    await settle();
    el.querySelector<HTMLButtonElement>('button.rows-more')!.click();
    await settle();
    expect(rows()).toBe(250);
    expect(el.querySelector('.more-rows')).toBeNull();
  });

  it('loads the next findings when the end of the list scrolls into view', async () => {
    const observers: { callback: IntersectionObserverCallback; observed: Element[] }[] = [];
    vi.stubGlobal('IntersectionObserver', class {
      private readonly entry: { callback: IntersectionObserverCallback; observed: Element[] };
      constructor(callback: IntersectionObserverCallback) { observers.push(this.entry = { callback, observed: [] }); }
      observe(target: Element) { this.entry.observed.push(target); }
      unobserve() { /* not needed */ }
      disconnect() { this.entry.observed = []; }
    });
    try {
      await render();
      await openFinding(Array.from({ length: 250 }, (_, i) => finding({ advisory_id: `CVE-2026-${1000 + i}` })));
      const reach = async () => {
        const live = observers.find(o => o.observed.length)!;
        live.callback([{ isIntersecting: true } as IntersectionObserverEntry], live as unknown as IntersectionObserver);
        await settle();
      };
      expect(el.querySelectorAll('tr.finding-row').length).toBe(100);
      expect(el.querySelector('button.rows-more')).toBeNull();
      await reach();
      expect(el.querySelectorAll('tr.finding-row').length).toBe(200);
      await reach();
      expect(el.querySelectorAll('tr.finding-row').length).toBe(250);
      expect(el.querySelector('.more-rows')).toBeNull();
    } finally { vi.unstubAllGlobals(); }
  });

  it('reloads a host with thousands of findings on every fourth poll only', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      await render();
      hostToggle('zeta.example.org').click();
      await settle();
      const many = Array.from({ length: 2001 }, (_, i) => finding({ advisory_id: `CVE-2026-${10000 + i}` }));
      http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail(many));
      await settle();
      for (let poll = 1; poll <= 3; poll++) {
        vi.advanceTimersByTime(15_000);
        http.expectOne(OVERVIEW).flush(overview());
        http.expectNone(`${OVERVIEW}/hosts/zeta.example.org`);
        await settle();
      }
      vi.advanceTimersByTime(15_000);
      http.expectOne(OVERVIEW).flush(overview());
      http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail(many));
      await settle();
    } finally { vi.useRealTimers(); }
  });

  it('copies the host report as Markdown', async () => {
    const written: string[] = [];
    Object.defineProperty(navigator, 'clipboard', { configurable: true,
      value: { writeText: (text: string) => { written.push(text); return Promise.resolve(); } } });
    await render();
    await openFinding([finding(), finding({ subject_kind: 'host', subject_key: 'zeta.example.org', containers: [],
      advisory_id: 'CVE-2026-7777', package: 'openssl', title: 'A | B', effective_rating: null, rated: false, pending: true })]);
    const button = el.querySelector<HTMLButtonElement>('.detail-head button.btn-copy')!;
    button.click();
    await settle();
    expect(button.textContent).toContain('Copied');
    expect(written[0]).toContain('# Fleet security report: zeta.example.org');
    expect(written[0].indexOf('## Host OS')).toBeLessThan(written[0].indexOf('## Container web-nginx-1'));
    expect(written[0]).toContain('| CVE-2026-7777 | openssl | 1.27.0 | 1.27.3 | CRITICAL | pending |');
    expect(written[0]).toContain('- Image: `nginx:1.27` (sha256:ab12)');
    expect(written[0]).toContain('### CVE-2026-1234 in nginx 1.27.0: unconfirmed');
    expect(written[0]).toContain('- Open question: Is http2 enabled in any nginx listen directive?');
  });

  it('copies all 21000 findings, including unloaded rows and filtered or collapsed sources', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } });
    await render();
    const many = Array.from({ length: 21000 }, (_, i) =>
      finding({ advisory_id: `CVE-2099-${10000 + i}`, severity: i === 20999 ? 'LOW' : 'HIGH', effective_rating: 'low' }));
    await openFinding(many);
    fixture.componentInstance.severityFilter.set('HIGH');
    await settle();
    expect(el.querySelectorAll('tr.finding-row')).toHaveLength(100);
    el.querySelectorAll<HTMLButtonElement>('button.source-toggle[aria-expanded="true"]').forEach(button => button.click());
    await settle();
    expect(el.querySelector('.finding-row')).toBeNull();
    el.querySelector<HTMLButtonElement>('.detail-head button.btn-copy')!.click();
    await settle();
    const report = writeText.mock.calls[0][0] as string;
    expect(report.match(/^\| CVE-/gm)).toHaveLength(21000);
    expect(report).toContain('| CVE-2099-30999 | nginx | 1.27.0 | 1.27.3 | LOW | low |');
  });

  it('grades the severity column by severity', async () => {
    await render();
    await openFinding(['CRITICAL', 'HIGH', 'MEDIUM', 'LOW', 'UNKNOWN'].map((severity, i) =>
      finding({ severity, advisory_id: `CVE-2026-000${i}` })));
    const cells = [...el.querySelectorAll<HTMLElement>('td[data-label="Severity"] .severity')];
    expect(cells.map(c => [c.textContent!.trim(), [...c.classList].filter(n => n.startsWith('sev-'))])).toEqual([
      ['CRITICAL', ['sev-critical']], ['HIGH', ['sev-high']], ['MEDIUM', ['sev-medium']],
      ['LOW', ['sev-low']], ['UNKNOWN', ['sev-unknown']],
    ]);
  });

  it('shows the assessment status only when it is not rated', async () => {
    await render();
    await openFinding([finding(), finding({ advisory_id: 'CVE-2026-5555', package: 'zlib', status: 'queued' })]);
    const rating = () => [...el.querySelectorAll('.evidence p')].find(p => p.textContent!.includes('Rating:'))!
      .textContent!.replace(/\s+/g, ' ').trim();
    expect(rating()).toBe('Rating: Unconfirmed · Rated');
    el.querySelectorAll<HTMLButtonElement>('button.finding-toggle')[1].click();
    await settle();
    expect(rating()).toBe('Rating: Unconfirmed · Rated · queued');
  });

  it('shows the rating placeholder until a rating is chosen', async () => {
    await render();
    await openFinding();
    const select = el.querySelector<HTMLSelectElement>('select.override-rating')!;
    expect(select.value).toBe('');
    expect(select.selectedOptions[0]?.textContent?.trim()).toBe('Choose a rating');
    await type(select, 'low');
    expect(fixture.componentInstance.overrideRating[7]).toBe('low');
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

  function keysIn(selector: string): string[] {
    return [...el.querySelectorAll(`${selector} .host-key`)].map(k => k.textContent!.trim());
  }
  function allKeys(): string[] { return [...el.querySelectorAll('.host-key')].map(k => k.textContent!.trim()); }

  it('keeps server order inside groups by kind and by a groups key', async () => {
    await render({
      counts: { critical: 4, relevant: 0, clean: 0, unknown: 0, pending: 0 },
      hosts: [
        host('h1.example.org', 'critical', { kind: 'vm', groups: { cluster: 'cluster-b' }, counts: counts({ urgent: 3 }) }),
        host('h2.example.org', 'critical', { kind: 'physical', groups: { cluster: 'cluster-a', system: 'db' }, counts: counts({ urgent: 2 }) }),
        host('h3.example.org', 'critical', { kind: 'vm', groups: { cluster: 'cluster-a' }, counts: counts({ urgent: 1 }) }),
        host('h0.example.org', 'critical', { kind: 'vm', groups: {}, counts: counts({ unconfirmed: 1 }) }),
      ],
      gaps: [], removed: [],
    });
    const grouping = el.querySelector<HTMLSelectElement>('select[name="grouping"]')!;
    expect([...grouping.options].map(o => o.value)).toEqual(['none', 'kind', 'cluster', 'system']);
    const sequence = () => [...el.querySelectorAll('.class-critical .group-label, .class-critical .host-key')]
      .map(n => n.textContent!.replace(/\s+/g, ' ').trim());
    expect(sequence()).toEqual(['h1.example.org', 'h2.example.org', 'h3.example.org', 'h0.example.org']);
    await type(grouping, 'kind');
    expect(sequence()).toEqual(['physical (1)', 'h2.example.org', 'vm (3)', 'h1.example.org', 'h3.example.org', 'h0.example.org']);
    await type(grouping, 'cluster');
    expect(sequence()).toEqual(['cluster-a (2)', 'h2.example.org', 'h3.example.org', 'cluster-b (1)', 'h1.example.org',
      'No cluster (1)', 'h0.example.org']);
    await type(grouping, 'none');
    expect(sequence()).toEqual(['h1.example.org', 'h2.example.org', 'h3.example.org', 'h0.example.org']);
  });

  it('rating filter including pending narrows the host lists', async () => {
    await render();
    const rating = el.querySelector<HTMLSelectElement>('select[name="rating"]')!;
    expect([...rating.options].map(o => o.value))
      .toEqual(['all', 'urgent', 'unconfirmed', 'relevant', 'low', 'not_relevant', 'pending']);
    await type(rating, 'pending');
    expect(allKeys()).toEqual(['alpha.example.org']);
    expect(el.querySelector('details.class-clean summary')!.textContent).toContain('(0)');
    await type(rating, 'urgent');
    expect(allKeys()).toEqual(['zeta.example.org']);
    await type(rating, 'unconfirmed');
    expect(keysIn('.class-critical')).toEqual(['zeta.example.org', 'alpha.example.org']);
    await type(rating, 'relevant');
    expect(allKeys()).toEqual(['rel01.example.org']);
    expect(el.querySelector('.class-critical')!.textContent).toContain('No critical hosts in this view');
    await type(rating, 'all');
    expect(allKeys().length).toBe(5);
  });

  it('text filter matches host key, display name and image refs', async () => {
    const data = overview();
    data.hosts[2] = host('rel01.example.org', 'relevant', { display_name: 'Billing primary', counts: counts({ relevant: 1 }) });
    data.hosts[3] = host('clean01.example.org', 'clean', {
      containers: [{ name: 'cache', image_id: 'sha256:cd34', image_ref: 'registry.example.org/cache:2', image_status: 'scanned' }] });
    await render(data);
    const search = el.querySelector<HTMLInputElement>('input[name="text"]')!;
    await type(search, 'ZETA');
    expect(allKeys()).toEqual(['zeta.example.org']);
    await type(search, 'billing');
    expect(allKeys()).toEqual(['rel01.example.org']);
    await type(search, 'cache:2');
    expect(allKeys()).toEqual(['clean01.example.org']);
    await type(search, 'nginx:1.27');
    expect(allKeys()).toEqual(['zeta.example.org', 'alpha.example.org', 'rel01.example.org', 'stale01.example.org']);
    await type(search, 'CVE-2026-1234');
    expect(allKeys()).toEqual([]);
    await type(search, '  ');
    expect(allKeys().length).toBe(5);
  });

  it("severity filter narrows an expanded host's findings", async () => {
    await render();
    hostToggle('zeta.example.org').click();
    await settle();
    http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`).flush(detail([
      finding(),
      finding({ advisory_id: 'CVE-2026-2222', package: 'libxml2', severity: 'HIGH', effective_rating: null, pending: true, assessment_id: 8 }),
      finding({ advisory_id: 'CVE-2026-3333', package: 'zlib', severity: 'MEDIUM', effective_rating: null, pending: false, assessment_id: null }),
    ]));
    await settle();
    await openSources();
    const advisories = () => [...el.querySelectorAll('tr.finding-row .finding-toggle')].map(b => b.textContent!.trim());
    expect(advisories()).toEqual(['CVE-2026-1234', 'CVE-2026-2222', 'CVE-2026-3333']);
    const severity = el.querySelector<HTMLSelectElement>('select[name="severity"]')!;
    expect([...severity.options].map(o => o.value)).toEqual(['all', 'CRITICAL', 'HIGH', 'MEDIUM', 'LOW']);
    await type(severity, 'HIGH');
    expect(advisories()).toEqual(['CVE-2026-2222']);
    expect(allKeys().length).toBe(5);
    await type(severity, 'LOW');
    expect(advisories()).toEqual([]);
    expect(el.querySelector('.findings tbody')!.textContent).toContain('No findings match the filters.');
    await type(severity, 'all');
    expect(advisories().length).toBe(3);
  });

  it('stops polling when destroyed', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      await render();
      vi.advanceTimersByTime(15_000);
      http.expectOne(OVERVIEW).flush(overview());
      await settle();
      vi.advanceTimersByTime(14_999);
      http.expectNone(OVERVIEW);
      fixture.destroy();
      vi.advanceTimersByTime(60_000);
      http.expectNone(OVERVIEW);
    } finally { vi.useRealTimers(); }
  });

  it('polling reloads expanded hosts quietly and keeps unsent drafts', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      await render();
      await openFinding();
      await type(el.querySelector<HTMLTextAreaElement>('textarea.answer-input')!, 'Draft answer that is not sent yet.');
      vi.advanceTimersByTime(15_000);
      await settle();
      expect(el.textContent).not.toContain('Loading findings of zeta.example.org');
      http.expectOne(OVERVIEW).flush(overview());
      http.expectOne(`${OVERVIEW}/hosts/zeta.example.org`)
        .flush(detail([finding({ rationale: 'Re-rated: the new host web02 also runs this image.' })]));
      await settle();
      await openSources();
      expect(el.textContent).toContain('Re-rated: the new host web02 also runs this image.');
      expect(el.querySelector<HTMLTextAreaElement>('textarea.answer-input')!.value).toBe('Draft answer that is not sent yet.');
    } finally { vi.useRealTimers(); }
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

  describe('standing facts', () => {
    const form = () => el.querySelector<HTMLFormElement>('form.note-form')!;
    const field = (name: string) => form().querySelector<HTMLInputElement | HTMLTextAreaElement>(`[name="${name}"]`)!;
    const save = () => el.querySelector<HTMLButtonElement>('button.note-save')!;

    it('lists each fact with its scope and the hosts it matches', async () => {
      const many = Array.from({ length: 7 }, (_, i) => `h${i}.example.org`);
      await render(overview(), [note(), note({ id: 4, compose_project: null, compose_service: null, image: 'docker.io/library/redis', hosts: [] }),
        note({ id: 5, compose_project: null, compose_service: null, group_name: 'cluster', group_value: 'cluster-a', hosts: many })]);
      const section = el.querySelector('details.class-notes')!;
      expect(section.querySelector('summary')!.textContent).toContain('Standing facts (3)');
      const items = [...section.querySelectorAll('li.note')];
      expect([...items[0].querySelectorAll('.scope-chip')].map(c => c.textContent)).toEqual(['Compose app / db']);
      expect(items[0].textContent).toContain('Matches 1 host: zeta.example.org');
      expect(items[1].querySelector('.no-match')!.textContent).toContain('Matches no current host');
      expect(items[2].textContent).toContain('cluster = cluster-a');
      expect(items[2].textContent).toContain('Matches 7 hosts: h0.example.org, h1.example.org, h2.example.org, h3.example.org, h4.example.org and 2 more');
    });

    it('adds a fact once it has a scope and 20 characters, sending blanks as unset', async () => {
      await render();
      expect(el.querySelector('details.class-notes')!.textContent).toContain('No standing facts yet.');
      await type(field('fact'), 'Only the application connects to this database.');
      expect(save().disabled).toBe(true);
      await type(field('compose_project'), ' app ');
      expect(save().disabled).toBe(false);
      save().click();
      await settle();
      const request = http.expectOne(r => r.method === 'POST' && r.url === NOTES);
      expect(request.request.body).toEqual({ host: null, group_name: null, group_value: null, compose_project: 'app',
        compose_service: null, image: null, fact: 'Only the application connects to this database.' });
      request.flush(note());
      await settle();
      http.expectOne(NOTES).flush([note()]);
      http.expectOne(OVERVIEW).flush(overview());
      await settle();
      expect(field('fact').value).toBe('');
      expect(el.querySelectorAll('li.note').length).toBe(1);
    });

    it('closes an unchanged edit without asking or saving', async () => {
      await render(overview(), [note()]);
      el.querySelector<HTMLButtonElement>('button.note-edit')!.click();
      await settle();
      const confirm = vi.spyOn(window, 'confirm');
      save().click();
      await settle();
      expect(confirm).not.toHaveBeenCalled();
      http.expectNone(r => r.method === 'PUT');
      expect(form().querySelector('h5')!.textContent).toContain('Add a standing fact');
      confirm.mockRestore();
    });

    it('edits a fact in the form after confirmation and can cancel', async () => {
      await render(overview(), [note()]);
      const edit = el.querySelector<HTMLButtonElement>('button.note-edit')!;
      expect(edit.getAttribute('aria-label')).toBe('Edit the standing fact for Compose app / db');
      edit.click();
      await settle();
      expect(form().querySelector('h5')!.textContent).toContain('Edit the standing fact');
      expect(field('compose_service').value).toBe('db');
      expect(document.activeElement).toBe(field('host'));
      await type(field('fact'), 'The database publishes no port; checked again on the host.');
      const confirm = vi.spyOn(window, 'confirm').mockReturnValueOnce(false).mockReturnValueOnce(true);
      save().click();
      await settle();
      http.expectNone(r => r.method === 'PUT');
      save().click();
      await settle();
      expect(confirm.mock.calls[1][0]).toContain('overrides are cleared');
      confirm.mockRestore();
      const request = http.expectOne(r => r.method === 'PUT' && r.url === `${NOTES}/3`);
      expect(request.request.body.fact).toBe('The database publishes no port; checked again on the host.');
      request.flush(note());
      await settle();
      http.expectOne(NOTES).flush([note()]);
      http.expectOne(OVERVIEW).flush(overview());
      await settle();
      expect(form().querySelector('h5')!.textContent).toContain('Add a standing fact');
      await settle();
      expect(fixture.componentInstance.busy()).toBe(false);
      el.querySelector<HTMLButtonElement>('button.note-edit')!.click();
      await settle();
      el.querySelector<HTMLButtonElement>('button.note-cancel')!.click();
      await settle();
      expect(field('compose_project').value).toBe('');
    });

    it('deletes a fact only after confirmation', async () => {
      await render(overview(), [note()]);
      const confirm = vi.spyOn(window, 'confirm').mockReturnValueOnce(false).mockReturnValueOnce(true);
      try {
        el.querySelector<HTMLButtonElement>('button.note-delete')!.click();
        await settle();
        http.expectNone(r => r.method === 'DELETE');
        el.querySelector<HTMLButtonElement>('button.note-delete')!.click();
        await settle();
        http.expectOne(r => r.method === 'DELETE' && r.url === `${NOTES}/3`).flush({ ok: true });
        await settle();
        http.expectOne(NOTES).flush([]);
        http.expectOne(OVERVIEW).flush(overview());
        await settle();
        expect(confirm).toHaveBeenCalledTimes(2);
        expect(el.querySelectorAll('li.note').length).toBe(0);
      } finally { confirm.mockRestore(); }
    });

    it('shows the server error and keeps the draft', async () => {
      await render();
      await type(field('host'), 'zeta.example.org');
      await type(field('fact'), 'This host is only reachable from the admin network.');
      save().click();
      await settle();
      http.expectOne(r => r.method === 'POST' && r.url === NOTES)
        .flush({ detail: 'The fleet has the maximum of 500 standing facts' }, { status: 409, statusText: 'Conflict' });
      await settle();
      expect(form().textContent).toContain('The fleet has the maximum of 500 standing facts');
      expect(field('fact').value).toBe('This host is only reachable from the admin network.');
    });

    it('reloads the facts with the Refresh button but not with the poll', async () => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      try {
        await render();
        vi.advanceTimersByTime(15_000);
        http.expectOne(OVERVIEW).flush(overview());
        http.expectNone(NOTES);
        await settle();
        el.querySelector<HTMLButtonElement>('.page-header .btn')!.click();
        await settle();
        http.expectOne(OVERVIEW).flush(overview());
        http.expectOne(NOTES).flush([note()]);
        await settle();
        expect(el.querySelectorAll('li.note').length).toBe(1);
      } finally { vi.useRealTimers(); }
    });

    it('shows no count while the facts are unknown', async () => {
      TestBed.configureTestingModule({ imports: [FleetSecurity], providers: [provideRouter([]), provideHttpClient(), provideHttpClientTesting()] });
      fixture = TestBed.createComponent(FleetSecurity);
      http = TestBed.inject(HttpTestingController);
      el = fixture.nativeElement;
      fixture.detectChanges();
      http.expectOne(OVERVIEW).flush(overview());
      http.expectOne(NOTES).flush({ detail: 'Agent runner unavailable' }, { status: 503, statusText: 'Unavailable' });
      await settle();
      const section = el.querySelector('details.class-notes')!;
      expect(section.querySelector('summary')!.textContent).toContain('Standing facts (…)');
      expect(section.querySelector('[role="alert"]')!.textContent).toContain('Agent runner unavailable');
    });
  });
});
