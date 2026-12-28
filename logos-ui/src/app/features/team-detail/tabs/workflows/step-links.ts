import { AiWorkflowStep } from '../../../../shared/models/team.model';

/** A label compared without case, quotes and repeated spaces, so a step name matches its diagram node. */
export function normalizeLabel(text: string | null | undefined): string {
  return (text ?? '').replace(/["']/g, '').replace(/\s+/g, ' ').trim().toLowerCase();
}

/** The steps of a workflow in their order, each with its number (1, 2, 3, ...). */
export function numberedSteps(steps: AiWorkflowStep[] | undefined): { step: AiWorkflowStep; number: number }[] {
  return [...(steps ?? [])]
    .sort((a, b) => a.sort_order - b.sort_order || a.id - b.id)
    .map((step, index) => ({ step, number: index + 1 }));
}

/** The key that ties a step row to its diagram node. */
export function stepKey(workflowId: number, stepId: number): string {
  return `${workflowId}:${stepId}`;
}

/** True if every word of `short` appears in `long`, in the same order ("apply action" in "apply checklist action"). */
function isWordSubsequence(short: string[], long: string[]): boolean {
  let at = 0;
  for (const word of long) {
    if (word === short[at]) at++;
    if (at === short.length) return true;
  }
  return short.length === 0;
}

/**
 * The step a diagram node belongs to. A step whose name equals the node label wins. Otherwise the step whose name
 * contains all words of the label in order (or the other way round), as long as exactly one step does. Failing that,
 * the one step that shares clearly the most words with the label. A name that
 * two steps share, or that no step has, links to nothing, so a number never points at the wrong node.
 */
export function stepForLabel(
  steps: { step: AiWorkflowStep; number: number }[],
  label: string,
): { step: AiWorkflowStep; number: number } | undefined {
  const wanted = normalizeLabel(label);
  if (!wanted) return undefined;
  const exact = steps.filter((s) => normalizeLabel(s.step.name) === wanted);
  if (exact.length > 0) return exact.length === 1 ? exact[0] : undefined;
  const words = wanted.split(' ');
  const close = steps.filter((s) => {
    const name = normalizeLabel(s.step.name).split(' ');
    return isWordSubsequence(words, name) || isWordSubsequence(name, words);
  });
  if (close.length > 0) return close.length === 1 ? close[0] : undefined;
  // Last resort: the step that shares the most words with the label, if it clearly beats the others.
  const scored = steps
    .map((s) => ({ s, ...sharedWords(words, normalizeLabel(s.step.name).split(' ')) }))
    .filter((c) => c.shared >= 2 && c.ratio >= 0.5)
    .sort((a, b) => b.ratio - a.ratio || b.shared - a.shared);
  if (scored.length === 0) return undefined;
  const tied = scored.length > 1 && scored[0].ratio === scored[1].ratio && scored[0].shared === scored[1].shared;
  return tied ? undefined : scored[0].s;
}

/** A word without its plural "s", so "question" and "questions" count as one. */
function stem(word: string): string {
  return word.length > 3 && word.endsWith('s') ? word.slice(0, -1) : word;
}

/** How many words two labels share, and that count as a share of the longer label. */
function sharedWords(a: string[], b: string[]): { shared: number; ratio: number } {
  const left = new Set(a.map(stem));
  const right = new Set(b.map(stem));
  let shared = 0;
  left.forEach((word) => {
    if (right.has(word)) shared++;
  });
  return { shared, ratio: shared / Math.max(left.size, right.size) };
}

/** The Mermaid node id of a drawn node: Mermaid names its SVG node `flowchart-<id>-<counter>`. */
export function mermaidNodeId(svgId: string | null | undefined): string | null {
  const match = /(?:^|-)flowchart-(.+)-\d+$/.exec(svgId ?? '');
  return match ? match[1] : null;
}

/**
 * The step of every node of one diagram, in the order of `nodes` (undefined: no step). A node is linked by its
 * Mermaid id when a step carries that id (the analysis names it). The rest is matched by name: exact names first, so
 * a short label such as "Refine" is only compared with the steps no other node took. Next to the node "Refine
 * selected part" it can only mean "Refine problem statement".
 */
export function linkNodes(
  steps: { step: AiWorkflowStep; number: number }[],
  nodes: { label: string; nodeId?: string | null }[],
): ({ step: AiWorkflowStep; number: number } | undefined)[] {
  const byId = nodes.map((node) => {
    if (!node.nodeId) return undefined;
    const holders = steps.filter((s) => s.step.node_id === node.nodeId);
    return holders.length === 1 ? holders[0] : undefined;
  });
  const claimedById = new Set(byId.filter((r) => r).map((r) => r!.step.id));
  const open = steps.filter((s) => !claimedById.has(s.step.id));
  // A node an id names, or an id two steps share, is never matched by name.
  const idDecided = nodes.map((node, i) => byId[i] !== undefined || steps.some((s) => node.nodeId && s.step.node_id === node.nodeId));
  const exact = nodes.map((node, i) => {
    if (idDecided[i]) return byId[i];
    const wanted = normalizeLabel(node.label);
    const found = open.filter((s) => wanted !== '' && normalizeLabel(s.step.name) === wanted);
    return found.length === 1 ? found[0] : undefined;
  });
  const claimed = new Set(exact.filter((r) => r).map((r) => r!.step.id));
  const exactNames = new Set(open.map((s) => normalizeLabel(s.step.name)));
  const free = open.filter((s) => !claimed.has(s.step.id));
  return exact.map((found, i) => {
    if (found || idDecided[i]) return found;
    // A label that names some step exactly but matched none uniquely (a shared name) stays unlinked.
    if (exactNames.has(normalizeLabel(nodes[i].label))) return undefined;
    return stepForLabel(free, nodes[i].label);
  });
}

/**
 * The label a drawn node shows. Newer Mermaid builds write it as SVG text with one line per `tspan`; older ones
 * use an HTML `.nodeLabel`. Lines are joined by a space, so "Instructor starts" and "check" read as one label.
 */
export function nodeLabel(node: Element): string {
  const html = node.querySelector('.nodeLabel, .label');
  if (html?.textContent) return html.textContent;
  const lines = Array.from(node.querySelectorAll('text tspan'))
    .map((line) => line.textContent ?? '')
    .filter((line) => line.trim() !== '');
  if (lines.length > 0) return lines.join(' ');
  return node.querySelector('text')?.textContent ?? '';
}
