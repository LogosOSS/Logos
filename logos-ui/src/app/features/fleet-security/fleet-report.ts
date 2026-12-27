import type { Finding, HostDetail, Rating } from './fleet-security';

/** One place findings come from on a host: its operating system packages, or one container. */
export interface FindingSource {
  id: string; kind: 'host' | 'container'; name: string;
  container: HostDetail['containers'][number] | null; findings: Finding[];
}

const ORDER: (Rating | 'pending')[] = ['urgent', 'unconfirmed', 'relevant', 'low', 'not_relevant', 'pending'];
const NAMES: Record<Rating | 'pending', string> = {
  urgent: 'urgent', unconfirmed: 'unconfirmed', relevant: 'relevant', low: 'low', not_relevant: 'not relevant', pending: 'pending',
};
/** Ratings whose rationale, action and questions the report spells out. */
const DETAILED: ReadonlySet<string> = new Set(['urgent', 'unconfirmed', 'relevant']);

export function osName(detail: HostDetail): string {
  const os = detail.host.os;
  return (os?.pretty_name || `${os?.id ?? ''} ${os?.version_id ?? ''}`).trim();
}

/** Count each rating once. A pending finding can already have a default rating. */
export function summarize(findings: Finding[]) {
  const counts = { urgent: 0, unconfirmed: 0, relevant: 0, low: 0, not_relevant: 0, pending: 0 };
  for (const finding of findings) {
    if (finding.effective_rating) counts[finding.effective_rating]++;
    if (finding.pending) counts.pending++;
  }
  return {
    critical: counts.urgent + counts.unconfirmed,
    ratings: ORDER.filter(key => counts[key]).map(key => `${counts[key]} ${NAMES[key]}`).join(' · '),
  };
}

function findingsLine(findings: Finding[]): string {
  const { ratings } = summarize(findings);
  return `- Findings: ${findings.length}${ratings ? ` (${ratings})` : ''}`;
}

/** Index each image once. Containers with the same image share the same list. */
export function findingSources(detail: HostDetail): FindingSource[] {
  const host: Finding[] = [];
  const images = new Map<string, { findings: Finding[]; critical: number }>();
  for (const f of detail.findings) {
    if (f.subject_kind === 'host') {
      host.push(f);
    } else if (f.subject_kind === 'image') {
      let image = images.get(f.subject_key);
      if (!image) {
        image = { findings: [], critical: 0 };
        images.set(f.subject_key, image);
      }
      image.findings.push(f);
      if (f.effective_rating === 'urgent' || f.effective_rating === 'unconfirmed') image.critical++;
    }
  }
  const critical = (c: HostDetail['containers'][number]) => images.get(c.image_id)?.critical ?? 0;
  const containers = [...detail.containers].sort((a, b) => critical(b) - critical(a) || a.name.localeCompare(b.name));
  return [
    { id: 'host', kind: 'host', name: 'Host OS', container: null, findings: host },
    ...containers.map((container): FindingSource => ({
      id: `container:${container.name}`, kind: 'container', name: container.name, container,
      findings: images.get(container.image_id)?.findings ?? [],
    })),
  ];
}

const cell = (value: string | null | undefined): string => (value ?? '').replace(/\s+/g, ' ').replaceAll('|', '\\|').trim() || '—';
const line = (value: string): string => value.replace(/\s+/g, ' ').trim();

function ratingName(f: Finding): string {
  if (f.effective_rating) return NAMES[f.effective_rating];
  return f.pending ? 'pending' : 'not assessed';
}

function section(source: FindingSource, detail: HostDetail): string[] {
  const out: string[] = [];
  if (source.container) {
    const c = source.container;
    out.push(`## Container ${c.name}`, '', `- Image: \`${c.image_ref}\` (${c.image_id})`);
    if (c.compose_project) out.push(`- Compose: project ${c.compose_project}${c.compose_service ? `, service ${c.compose_service}` : ''}`);
    if (c.image_status !== 'scanned') out.push(`- Scan: ${c.image_status.replaceAll('_', ' ')}`);
  } else {
    out.push('## Host OS', '', `- Operating system: ${osName(detail) || 'unknown'}${detail.host.kernel ? `, kernel ${detail.host.kernel}` : ''}`);
    if (detail.host.packages_scan === 'not_reported') out.push('- Scan: host packages not reported');
  }
  const findings = source.findings;
  out.push(findingsLine(findings), '');
  if (!findings.length) return out;
  out.push('| Advisory | Package | Installed | Fixed | Severity | Rating |', '|---|---|---|---|---|---|');
  for (const f of findings) {
    out.push(`| ${cell(f.advisory_id)}${f.known_exploited ? ' (exploited)' : ''} | ${cell(f.package)} | ${cell(f.installed_version)} | ` +
      `${cell(f.fixed_version)} | ${cell(f.severity)} | ${ratingName(f)} |`);
  }
  out.push('');
  for (const f of findings.filter(x => DETAILED.has(x.effective_rating ?? ''))) {
    out.push(`### ${f.advisory_id} in ${f.package} ${f.installed_version}: ${ratingName(f)}`, '');
    if (f.title) out.push(`- Title: ${line(f.title)}`);
    if (f.override) out.push(`- Admin override: ${line(f.override.reason)}`);
    if (f.rationale) out.push(`- Rationale: ${line(f.rationale)}`);
    if (f.recommended_action) out.push(`- Recommended action: ${line(f.recommended_action)}`);
    for (const q of f.questions) out.push(`- Open question: ${line(q.question)}`);
    out.push('');
  }
  return out;
}

/** The host's findings as Markdown, one section for the operating system and one for each container. */
export function hostReport(detail: HostDetail): string {
  const host = detail.host;
  const groups = Object.keys(host.groups ?? {}).sort((a, b) => a.localeCompare(b)).map(k => `${k} ${host.groups[k]}`);
  const head = [
    `# Fleet security report: ${host.key}`, '',
    `- Host: ${[host.kind, ...groups].join(', ')}`,
    `- Class: ${host.class ?? 'removed'}`,
    findingsLine(detail.findings),
  ];
  if (host.coverage !== 'ok') head.push(`- Coverage: ${host.coverage.replaceAll('_', ' ')}${host.coverage_reason ? `: ${host.coverage_reason}` : ''}`);
  head.push('- Ratings: urgent and unconfirmed need action; details follow each table for urgent, unconfirmed and relevant findings.', '');
  return [...head, ...findingSources(detail).flatMap(source => section(source, detail))].join('\n').trimEnd() + '\n';
}
