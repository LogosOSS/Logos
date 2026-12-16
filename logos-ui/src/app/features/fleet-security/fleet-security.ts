import { ChangeDetectionStrategy, Component, DestroyRef, ElementRef, OnInit, Signal, computed, inject, signal, viewChild } from '@angular/core';
import { DatePipe, NgTemplateOutlet } from '@angular/common';
import { FormsModule } from '@angular/forms';
import { RouterLink } from '@angular/router';
import { HttpClient, HttpErrorResponse } from '@angular/common/http';
import { Observable, firstValueFrom } from 'rxjs';
import { CopyButton } from '../../shared/components/copy-button/copy-button';
import { FindingSource, findingSources, hostReport, osName, summarize } from './fleet-report';
import { WhenVisible } from './when-visible';

export const RATINGS = ['urgent', 'unconfirmed', 'relevant', 'low', 'not_relevant'] as const;
export type Rating = typeof RATINGS[number];
type HostClass = 'critical' | 'relevant' | 'clean' | 'unknown';
type RatingCounts = Record<Rating | 'pending', number>;

export interface Container { name: string; image_id: string; image_ref: string; image_status: string }
interface FleetHost {
  key: string; display_name: string; kind: string; groups: Record<string, string>; coverage: string;
  coverage_reason: string | null; class: HostClass; fully_scanned: boolean; packages_scan: string | null;
  counts: RatingCounts; containers: Container[];
}
interface Gap { image_id: string; status: string; gap_reason: string | null; repositories: string[]; image_refs: string[]; hosts: string[] }
interface RemovedHost { key: string; display_name: string; kind: string; groups: Record<string, string>; removed_at: string }
interface Overview {
  counts: { critical: number; relevant: number; clean: number; unknown: number; pending: number };
  hosts: FleetHost[]; gaps: Gap[]; removed: RemovedHost[];
  configuration_repository?: { repo_slug: string; branch: string } | null; configuration_reason?: string | null;
}
const CONFIGURATION_REASONS: Record<string, string> = {
  no_ingest_team: 'the security ingest team is not configured.',
  no_link: 'link one on the security ingest team.',
  several_links: 'the security ingest team links more than one repository.',
  no_key: 'its link on the security ingest team has no active deploy key.',
};
interface Answer { question: string; answer: string; by?: string; at?: string }
interface Override { rating: Rating; reason: string; by?: string; at?: string }
export interface Finding {
  subject_kind: string; subject_key: string; containers: string[]; target: string; advisory_id: string;
  title: string | null; package: string; installed_version: string; fixed_version: string | null; severity: string;
  known_exploited: boolean; effective_rating: Rating | null; rated: boolean; pending: boolean;
  assessment_id: number | null; status: string | null; rationale: string | null; recommended_action: string | null;
  questions: { question: string; hosts: string[] }[]; answers: Answer[]; override: Override | null; session_id: number | null;
}
export interface HostDetail {
  host: Omit<FleetHost, 'containers'> & { os: { id?: string; version_id?: string; pretty_name?: string | null } | null; kernel: string | null };
  containers: (Container & { compose_project: string | null; compose_service: string | null })[];
  findings: Finding[];
}
interface SourceView extends FindingSource { critical: number; counts: string }
interface DetailState { loading: boolean; error: string; data: HostDetail | null }
interface FleetEvent {
  id: number; status: string; created_by: string; created_at: string;
  detail: { rating?: string; reason?: string; question?: string; answer?: string; error?: string; override?: Override | null;
    omitted_notes?: number; } | null;
}
interface HostGroup { label: string; hosts: FleetHost[] }
export interface FleetNote {
  id: number; host: string | null; group_name: string | null; group_value: string | null;
  compose_project: string | null; compose_service: string | null; image: string | null; fact: string;
  created_by: string; created_at: string; updated_by: string; updated_at: string; hosts: string[];
}
type NoteDraft = Record<'host' | 'group_name' | 'group_value' | 'compose_project' | 'compose_service' | 'image' | 'fact', string>;
const EMPTY_NOTE: NoteDraft = { host: '', group_name: '', group_value: '', compose_project: '', compose_service: '', image: '', fact: '' };
const LISTED_HOSTS = 5;
/** Findings of one source that are rendered at first; each further page follows when the reader scrolls to the end. */
const ROW_PAGE = 100;
/** A host with more findings than this is reloaded by every fourth poll only: its detail is megabytes of JSON. */
const LARGE_HOST = 2000;
const LARGE_HOST_POLLS = 4;
type EventState = FleetEvent[] | 'loading' | { error: string };

const BASE = '/api/agent/security/fleet';
const MIN_TEXT = 20;
export const RATING_LABELS: Record<Rating, string> = {
  urgent: 'Urgent', unconfirmed: 'Unconfirmed', relevant: 'Relevant', low: 'Low', not_relevant: 'Not relevant',
};
const EVENT_LABELS: Record<string, string> = {
  rated: 'Rated', failed: 'Assessment failed', answered: 'Answered', override: 'Override set',
  override_removed: 'Override removed', override_cleared: 'Override cleared by new evidence',
};

function without<T>(map: Record<number, T>, id: number): Record<number, T> {
  const next = { ...map };
  delete next[id];
  return next;
}

@Component({
  selector: 'app-fleet-security', imports: [CopyButton, DatePipe, FormsModule, NgTemplateOutlet, RouterLink, WhenVisible],
  templateUrl: './fleet-security.html',
  // The incidents stylesheet carries the shared security vocabulary; this page adds only its own rules.
  styleUrls: ['../security-incidents/security-incidents.scss', './fleet-security.scss'],
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class FleetSecurity implements OnInit {
  private readonly http = inject(HttpClient);
  private readonly destroyRef = inject(DestroyRef);
  readonly ratings = RATINGS;
  readonly severities = ['CRITICAL', 'HIGH', 'MEDIUM', 'LOW'];
  readonly minText = MIN_TEXT;
  readonly data = signal<Overview | null>(null);
  readonly error = signal('');
  readonly loading = signal(true);
  readonly busy = signal(false);
  readonly ratingFilter = signal('all');
  readonly severityFilter = signal('all');
  readonly text = signal('');
  readonly grouping = signal('none');
  readonly expandedHosts = signal<ReadonlySet<string>>(new Set());
  readonly details = signal<Record<string, DetailState>>({});
  readonly expandedSources = signal<ReadonlySet<string>>(new Set());
  readonly rowLimits = signal<Record<string, number>>({});
  private polls = 0;
  readonly expandedFinding = signal<string | null>(null);
  readonly events = signal<Record<number, EventState>>({});
  readonly actionError = signal<{ id: number; message: string } | null>(null);
  readonly notes = signal<FleetNote[] | null>(null);
  readonly notesError = signal('');
  readonly noteError = signal('');
  readonly editingNote = signal<number | null>(null);
  private readonly noteHost = viewChild<ElementRef<HTMLInputElement>>('noteHost');
  noteDraft: NoteDraft = { ...EMPTY_NOTE };
  private editedNote: NoteDraft | null = null;
  answerDrafts: Record<string, string> = {};
  overrideRating: Record<number, string> = {};
  overrideReason: Record<number, string> = {};

  readonly groupKeys = computed(() =>
    [...new Set((this.data()?.hosts ?? []).flatMap(h => Object.keys(h.groups ?? {})))].sort((a, b) => a.localeCompare(b)));
  readonly filtered = computed(() => {
    const rating = this.ratingFilter();
    const text = this.text().trim().toLowerCase();
    return (this.data()?.hosts ?? []).filter(h =>
      (rating === 'all' || (h.counts?.[rating as Rating | 'pending'] ?? 0) > 0) &&
      (!text || [h.key, h.display_name, ...h.containers.map(c => c.image_ref)].some(v => v?.toLowerCase().includes(text))));
  });
  readonly classes = computed(() => {
    const hosts = this.filtered();
    const pick = (cls: HostClass) => hosts.filter(h => h.class === cls);
    const critical = pick('critical'), relevant = pick('relevant'), clean = pick('clean'), unknown = pick('unknown');
    return {
      critical: this.group(critical), relevant: this.group(relevant), clean: this.group(clean), unknown: this.group(unknown),
      sizes: { critical: critical.length, relevant: relevant.length, clean: clean.length, unknown: unknown.length },
    };
  });

  ngOnInit(): void {
    void this.refresh();
    void this.loadNotes();
    const timer = setInterval(() => void this.refresh(true, true), 15_000);
    this.destroyRef.onDestroy(() => clearInterval(timer));
  }

  /**
   * Reloads the overview and, with `withHosts`, the detail of every expanded host. A quiet reload
   * (the 15 s poll) keeps the current findings on screen until the new ones arrive. Unsent answer
   * and override drafts live outside the host detail, so a reload keeps them.
   */
  async refresh(withHosts = false, quiet = false): Promise<void> {
    if (quiet) this.polls++;
    const hosts = withHosts ? [...this.expandedHosts()].filter(key => !quiet || this.pollDue(key)).map(key => this.loadHost(key, quiet)) : [];
    try { this.data.set(await firstValueFrom(this.http.get<Overview>(BASE))); this.error.set(''); }
    catch (e) { this.error.set(this.message(e)); }
    finally { this.loading.set(false); }
    await Promise.all(hosts);
  }

  private pollDue(key: string): boolean {
    const findings = this.details()[key]?.data?.findings.length ?? 0;
    return findings <= LARGE_HOST || this.polls % LARGE_HOST_POLLS === 0;
  }

  /** The Refresh button: everything on the page, including the standing facts the poll leaves alone. */
  async reload(): Promise<void> { await Promise.all([this.refresh(true), this.loadNotes()]); }

  async loadNotes(): Promise<void> {
    try { this.notes.set(await firstValueFrom(this.http.get<FleetNote[]>(`${BASE}/notes`))); this.notesError.set(''); }
    catch (e) { this.notesError.set(this.message(e)); }
  }
  scopeParts(n: FleetNote): string[] {
    const parts: string[] = [];
    if (n.host) parts.push(`Host ${n.host}`);
    if (n.group_name) parts.push(`${n.group_name} = ${n.group_value}`);
    if (n.compose_project) parts.push(`Compose ${n.compose_project}${n.compose_service ? ' / ' + n.compose_service : ''}`);
    if (n.image) parts.push(`Image ${n.image}`);
    return parts;
  }
  matchText(n: FleetNote): string {
    if (!n.hosts.length) return 'Matches no current host';
    const listed = n.hosts.slice(0, LISTED_HOSTS).join(', ');
    const more = n.hosts.length > LISTED_HOSTS ? ` and ${n.hosts.length - LISTED_HOSTS} more` : '';
    return `Matches ${n.hosts.length === 1 ? '1 host' : n.hosts.length + ' hosts'}: ${listed}${more}`;
  }
  hasScope(d: NoteDraft): boolean {
    return [d.host, d.group_name, d.compose_project, d.image].some(v => v.trim());
  }
  canSaveNote(): boolean { return this.hasScope(this.noteDraft) && this.hasText(this.noteDraft.fact); }
  editNote(n: FleetNote): void {
    this.editingNote.set(n.id);
    this.noteError.set('');
    this.noteDraft = {
      host: n.host ?? '', group_name: n.group_name ?? '', group_value: n.group_value ?? '',
      compose_project: n.compose_project ?? '', compose_service: n.compose_service ?? '', image: n.image ?? '', fact: n.fact,
    };
    this.editedNote = { ...this.noteDraft };
    // The form sits below the list: bring it into view and put the focus in its first field.
    const field = this.noteHost()?.nativeElement;
    field?.scrollIntoView?.({ block: 'center' });
    field?.focus();
  }
  scopeLabel(n: FleetNote): string { return this.scopeParts(n).join(', '); }
  cancelNote(): void {
    this.editingNote.set(null); this.noteError.set(''); this.noteDraft = { ...EMPTY_NOTE }; this.editedNote = null;
  }
  private unchanged(): boolean {
    const before = this.editedNote;
    return before !== null && (Object.keys(before) as (keyof NoteDraft)[])
      .every(k => before[k].trim() === this.noteDraft[k].trim());
  }
  async saveNote(): Promise<void> {
    if (!this.canSaveNote()) return;
    const id = this.editingNote();
    // Saving an unchanged fact would rate its findings again for nothing.
    if (id !== null && this.unchanged()) { this.cancelNote(); return; }
    if (id !== null && !window.confirm(
      'Save the changed standing fact? The findings it matches are rated again, and their overrides are cleared.')) return;
    const body = Object.fromEntries(Object.entries(this.noteDraft).map(([k, v]) => [k, v.trim() || null]));
    await this.noteAction(() => id === null
      ? this.http.post(`${BASE}/notes`, body) : this.http.put(`${BASE}/notes/${id}`, body), true);
  }
  async deleteNote(n: FleetNote): Promise<void> {
    if (!window.confirm(
      `Delete this standing fact? The findings it matches are rated again, and their overrides are cleared.\n\n${n.fact}`)) return;
    await this.noteAction(() => this.http.delete(`${BASE}/notes/${n.id}`), this.editingNote() === n.id);
  }
  /** A changed fact queues the findings it matches again, so the overview is reloaded with the facts. */
  private async noteAction(request: () => Observable<unknown>, resetForm: boolean): Promise<void> {
    this.busy.set(true); this.noteError.set('');
    try { await firstValueFrom(request()); }
    catch (e) { this.noteError.set(this.message(e)); this.busy.set(false); return; }
    if (resetForm) this.cancelNote();
    try { await Promise.all([this.loadNotes(), this.refresh(true, true)]); }
    finally { this.busy.set(false); }
  }

  /** Groups keep the server order of their hosts; the groups themselves are sorted by label. */
  private group(hosts: FleetHost[]): HostGroup[] {
    const by = this.grouping();
    if (by === 'none') return [{ label: '', hosts }];
    const groups = new Map<string, FleetHost[]>();
    for (const h of hosts) {
      const label = by === 'kind' ? (h.kind || 'No kind') : (h.groups?.[by] ?? `No ${by}`);
      groups.set(label, [...(groups.get(label) ?? []), h]);
    }
    return [...groups.entries()].sort(([a], [b]) => a.localeCompare(b)).map(([label, list]) => ({ label, hosts: list }));
  }

  criticalCount(h: FleetHost): number { return (h.counts?.urgent ?? 0) + (h.counts?.unconfirmed ?? 0); }
  countParts(h: FleetHost): string[] {
    const parts = RATINGS.filter(r => (h.counts?.[r] ?? 0) > 0).map(r => `${h.counts[r]} ${this.label(r).toLowerCase()}`);
    if ((h.counts?.pending ?? 0) > 0) parts.push(`${h.counts.pending} pending`);
    return parts;
  }
  groupValues(groups: Record<string, string> | null): string[] {
    const g = groups ?? {};
    return Object.keys(g).sort((a, b) => a.localeCompare(b)).map(k => g[k]);
  }
  coverageText(h: FleetHost): string {
    if (h.coverage !== 'ok') return `${this.words(h.coverage)}${h.coverage_reason ? ': ' + h.coverage_reason : ''}`;
    const gaps = h.containers.filter(c => c.image_status !== 'scanned').map(c => `${c.image_ref} ${this.words(c.image_status)}`);
    if (h.packages_scan === 'not_reported') gaps.push('host packages not reported');
    return `not fully scanned${gaps.length ? ': ' + gaps.join(', ') : ''}`;
  }
  words(value: string): string { return value.replaceAll('_', ' '); }
  /** Typed views of `ng-template` context values. */
  asGroups(groups: HostGroup[]): HostGroup[] { return groups; }
  asFinding(finding: Finding): Finding { return finding; }
  shortId(id: string): string { return id.startsWith('sha256:') ? id.slice(0, 19) + '…' : id; }

  isExpanded(key: string): boolean { return this.expandedHosts().has(key); }
  toggleHost(key: string): void {
    const next = new Set(this.expandedHosts());
    if (next.delete(key)) { this.expandedHosts.set(next); return; }
    next.add(key);
    this.expandedHosts.set(next);
    void this.loadHost(key);
  }
  private async loadHost(key: string, quiet = false): Promise<void> {
    const previous = this.details()[key]?.data ?? null;
    if (!quiet || !previous) this.details.update(d => ({ ...d, [key]: { loading: true, error: '', data: previous } }));
    try {
      const data = await firstValueFrom(this.http.get<HostDetail>(`${BASE}/hosts/${encodeURIComponent(key)}`));
      this.details.update(d => ({ ...d, [key]: { loading: false, error: '', data } }));
    } catch (e) {
      this.details.update(d => ({ ...d, [key]: { loading: false, error: this.message(e), data: previous } }));
    }
  }

  // Scrolling and editing a draft must not scan every finding again.
  private readonly sourceCache = new WeakMap<HostDetail, Signal<SourceView[]>>();
  sources(detail: HostDetail): SourceView[] {
    let view = this.sourceCache.get(detail);
    if (!view) {
      const sources = findingSources(detail);
      view = computed(() => sources.map(source => {
        const findings = this.visibleFindings(source.findings);
        const { critical, ratings } = summarize(findings);
        const total = findings.length === 1 ? '1 finding' : `${findings.length} findings`;
        const empty = this.findingsFiltered() ? 'No findings match the filters' : 'No findings';
        const counts = findings.length ? [ratings, total].filter(Boolean).join(' · ') : empty;
        return { ...source, findings, critical, counts };
      }));
      this.sourceCache.set(detail, view);
    }
    return view();
  }
  isSourceOpen(id: string): boolean { return this.expandedSources().has(id); }
  toggleSource(id: string): void {
    const next = new Set(this.expandedSources());
    if (next.delete(id)) {
      this.rowLimits.update(limits => ({ ...limits, [id]: ROW_PAGE }));
    } else {
      next.add(id);
    }
    this.expandedSources.set(next);
  }
  /** The findings of a source that are rendered; the rest follow page by page as the reader scrolls. */
  rows(sourceId: string, findings: Finding[]): Finding[] { return findings.slice(0, this.rowLimits()[sourceId] ?? ROW_PAGE); }
  hiddenRows(sourceId: string, findings: Finding[]): number { return Math.max(0, findings.length - (this.rowLimits()[sourceId] ?? ROW_PAGE)); }
  showMoreRows(sourceId: string): void {
    this.rowLimits.update(limits => ({ ...limits, [sourceId]: (limits[sourceId] ?? ROW_PAGE) + ROW_PAGE }));
  }
  readonly autoLoad = typeof IntersectionObserver !== 'undefined';
  readonly rowPage = ROW_PAGE;
  findingsFiltered(): boolean { return this.ratingFilter() !== 'all' || this.severityFilter() !== 'all'; }
  osName(detail: HostDetail): string { return osName(detail); }
  /** The Markdown report of a host, built when the copy button is selected. */
  reportOf(detail: HostDetail): () => string {
    let build = this.reportCache.get(detail);
    if (!build) this.reportCache.set(detail, build = () => hostReport(detail));
    return build;
  }
  private readonly reportCache = new WeakMap<HostDetail, () => string>();

  private visibleFindings(findings: Finding[]): Finding[] {
    if (!this.findingsFiltered()) return findings;
    const rating = this.ratingFilter(), severity = this.severityFilter();
    return findings.filter(f => (severity === 'all' || f.severity === severity) &&
      (rating === 'all' || (rating === 'pending' ? f.pending : f.effective_rating === rating)));
  }
  findingKey(f: Finding): string {
    return [f.subject_kind, f.subject_key, f.target, f.advisory_id, f.package, f.installed_version].join('|');
  }
  findingId(hostKey: string, f: Finding): string { return `${hostKey}|${this.findingKey(f)}`; }
  ratingText(f: Finding): string {
    if (f.effective_rating) return this.label(f.effective_rating);
    if (f.assessment_id !== null && f.status === 'failed') return 'failed';
    return f.pending || f.assessment_id !== null ? 'pending' : '—';
  }
  sourceText(f: Finding): string {
    if (f.override) return 'Override';
    if (f.rated) return 'Rated';
    return f.effective_rating ? 'Default' : '—';
  }
  toggleFinding(id: string): void {
    this.expandedFinding.set(this.expandedFinding() === id ? null : id);
    this.actionError.set(null);
  }

  draftKey(f: Finding, question: string): string { return `${f.assessment_id}|${question}`; }
  hasText(value: string | undefined): boolean { return (value ?? '').trim().length >= MIN_TEXT; }

  async submitAnswer(hostKey: string, f: Finding, question: string): Promise<void> {
    const key = this.draftKey(f, question);
    const answer = (this.answerDrafts[key] ?? '').trim();
    if (f.assessment_id === null || answer.length < MIN_TEXT) return;
    if (await this.act(hostKey, f.assessment_id, 'POST', '/answers', { question, answer })) delete this.answerDrafts[key];
  }
  async submitOverride(hostKey: string, f: Finding): Promise<void> {
    const id = f.assessment_id;
    if (id === null) return;
    const rating = this.overrideRating[id], reason = (this.overrideReason[id] ?? '').trim();
    if (!rating || reason.length < MIN_TEXT) return;
    if (await this.act(hostKey, id, 'POST', '/override', { rating, reason })) {
      delete this.overrideRating[id]; delete this.overrideReason[id];
    }
  }
  async removeOverride(hostKey: string, f: Finding): Promise<void> {
    if (f.assessment_id !== null) await this.act(hostKey, f.assessment_id, 'DELETE', '/override');
  }
  private async act(hostKey: string, id: number, method: 'POST' | 'DELETE', path: string, body?: unknown): Promise<boolean> {
    this.busy.set(true); this.actionError.set(null);
    const url = `${BASE}/assessments/${id}${path}`;
    try {
      await firstValueFrom(method === 'POST' ? this.http.post(url, body) : this.http.delete(url));
    } catch (e) {
      this.actionError.set({ id, message: this.message(e) });
      this.busy.set(false);
      return false;
    }
    this.events.update(e => without(e, id));
    try { await Promise.all([this.loadHost(hostKey), this.refresh()]); }
    finally { this.busy.set(false); }
    return true;
  }

  eventState(id: number): EventState | undefined { return this.events()[id]; }
  eventList(id: number): FleetEvent[] | null {
    const state = this.events()[id];
    return Array.isArray(state) ? state : null;
  }
  eventError(id: number): string {
    const state = this.events()[id];
    return state !== undefined && typeof state === 'object' && !Array.isArray(state) ? state.error : '';
  }
  async toggleEvents(id: number): Promise<void> {
    if (this.events()[id] !== undefined) { this.events.update(e => without(e, id)); return; }
    this.events.update(e => ({ ...e, [id]: 'loading' }));
    try {
      const list = await firstValueFrom(this.http.get<FleetEvent[]>(`${BASE}/assessments/${id}/events`));
      this.events.update(e => (e[id] === 'loading' ? { ...e, [id]: list } : e));
    } catch (err) { this.events.update(e => (e[id] === 'loading' ? { ...e, [id]: { error: this.message(err) } } : e)); }
  }
  /** Which configuration repository fleet sessions read, or why there is none. */
  configurationText(o: Overview): string | null {
    const repository = o.configuration_repository;
    if (repository) return `Configuration repository: ${repository.repo_slug} (${repository.branch})`;
    const reason = o.configuration_reason ? CONFIGURATION_REASONS[o.configuration_reason] : undefined;
    return reason ? `No configuration repository: ${reason}` : null;
  }
  eventLabel(status: string): string { return EVENT_LABELS[status] ?? status; }
  eventText(e: FleetEvent): string {
    const d = e.detail ?? {};
    if (d.question && d.answer) return `${d.question} — ${d.answer}`;
    if (d.reason) return `${d.rating ? this.label(d.rating) + ': ' : ''}${d.reason}`;
    if (d.override) return `${this.label(d.override.rating)}: ${d.override.reason}`;
    if (d.error) return d.error;
    if (d.omitted_notes) {
      return `${d.omitted_notes} standing ${d.omitted_notes === 1 ? 'fact was' : 'facts were'} left out to fit the analysis`;
    }
    return d.rating ? this.label(d.rating) : '';
  }
  label(rating: string): string { return RATING_LABELS[rating as Rating] ?? rating; }

  private message(e: unknown): string {
    if (e instanceof HttpErrorResponse) {
      const detail = e.error?.detail;
      if (typeof detail === 'string') return detail;
      if (Array.isArray(detail)) {
        const text = detail.map(d => (typeof d?.msg === 'string' ? d.msg : '')).filter(Boolean).join('; ');
        if (text) return text;
      }
    }
    return 'The request failed. Check the agent runner, then try again.';
  }
}
