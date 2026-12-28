import { AiWorkflowStep } from '../../../../shared/models/team.model';
import { linkNodes, mermaidNodeId, nodeLabel, normalizeLabel, numberedSteps, stepForLabel, stepKey } from './step-links';

function step(id: number, name: string, sort_order: number): AiWorkflowStep {
  return { id, name, sort_order, tag: null };
}

describe('step links', () => {
  it('numbers the steps by sort order, starting at 1', () => {
    const numbered = numberedSteps([step(7, 'Verify issues', 2), step(5, 'Structural check', 0), step(6, 'Semantic check', 1)]);
    expect(numbered.map((s) => [s.step.name, s.number])).toEqual([
      ['Structural check', 1],
      ['Semantic check', 2],
      ['Verify issues', 3],
    ]);
  });

  it('breaks a sort order tie by id', () => {
    expect(numberedSteps([step(2, 'b', 0), step(1, 'a', 0)]).map((s) => s.step.id)).toEqual([1, 2]);
  });

  it('handles a workflow without steps', () => {
    expect(numberedSteps(undefined)).toEqual([]);
  });

  it('ignores case, quotes and repeated spaces when it compares labels', () => {
    expect(normalizeLabel('  "Structural   Check" ')).toBe('structural check');
  });

  it('links a node to the step with the same name', () => {
    const steps = numberedSteps([step(1, 'Structural check', 0), step(2, 'Semantic check', 1)]);
    expect(stepForLabel(steps, 'semantic CHECK')?.number).toBe(2);
  });

  it('links nothing for an unknown label or a name that two steps share', () => {
    const steps = numberedSteps([step(1, 'Check', 0), step(2, 'Check', 1), step(3, 'Show', 2)]);
    expect(stepForLabel(steps, 'Check')).toBeUndefined();
    expect(stepForLabel(steps, 'Elsewhere')).toBeUndefined();
    expect(stepForLabel(steps, '')).toBeUndefined();
  });

  it('links a node whose label is a shortened step name, if one step fits', () => {
    const steps = numberedSteps([step(1, 'Infer competencies', 0), step(2, 'Apply checklist action', 1)]);
    expect(stepForLabel(steps, 'Apply action')?.number).toBe(2);
  });

  it('links a node whose label is longer than the step name', () => {
    const steps = numberedSteps([step(1, 'Verify issues', 0), step(2, 'Show', 1)]);
    expect(stepForLabel(steps, 'Verify all issues')?.number).toBe(1);
  });

  it('links nothing when two steps fit a shortened label', () => {
    const steps = numberedSteps([step(1, 'Check structure', 0), step(2, 'Check semantics', 1)]);
    expect(stepForLabel(steps, 'Check')).toBeUndefined();
  });

  it('prefers the exact name over a longer one that contains it', () => {
    const steps = numberedSteps([step(1, 'Check', 0), step(2, 'Check structure', 1)]);
    expect(stepForLabel(steps, 'Check')?.number).toBe(1);
  });

  it('builds a key from the workflow and the step', () => {
    expect(stepKey(4, 9)).toBe('4:9');
  });

  it('lets a short label take the step that no other node named exactly', () => {
    const steps = numberedSteps([
      step(1, 'Generate problem statement', 0),
      step(2, 'Rewrite problem statement', 1),
      step(3, 'Refine problem statement', 2),
      step(4, 'Refine selected part', 3),
    ]);
    const linked = linkNodes(
      steps,
      ['Instructor opens editor', 'Generate', 'Rewrite', 'Refine', 'Refine selected part'].map((label) => ({ label })),
    );
    expect(linked.map((l) => l?.number)).toEqual([undefined, 1, 2, 3, 4]);
  });

  it('still links nothing for a short label when two free steps fit', () => {
    const steps = numberedSteps([step(1, 'Refine text', 0), step(2, 'Refine code', 1)]);
    expect(linkNodes(steps, [{ label: 'Refine' }]).map((l) => l?.number)).toEqual([undefined]);
  });

  it('links a label that differs from the step name in one word', () => {
    const steps = numberedSteps([step(1, 'Generate quiz questions', 0), step(2, 'Refine quiz question', 1)]);
    expect(stepForLabel(steps, 'Refine one question')?.number).toBe(2);
  });

  it('does not link a label that only shares one word with a step', () => {
    const steps = numberedSteps([step(1, 'Generate quiz questions', 0), step(2, 'Refine quiz question', 1)]);
    expect(stepForLabel(steps, 'Instructor reviews questions')).toBeUndefined();
  });

  it('does not link a label that two steps share equally many words with', () => {
    const steps = numberedSteps([step(1, 'Refine quiz question', 0), step(2, 'Refine exam question', 1)]);
    expect(stepForLabel(steps, 'Refine one question')).toBeUndefined();
  });

  it('reads the Mermaid node id from the id of the drawn node', () => {
    expect(mermaidNodeId('flowchart-B-3')).toBe('B');
    expect(mermaidNodeId('mermaid-17-flowchart-gen_1-12')).toBe('gen_1');
    expect(mermaidNodeId('something-else')).toBeNull();
    expect(mermaidNodeId(null)).toBeNull();
  });

  it('links a node by its Mermaid id, whatever its label says', () => {
    const steps = numberedSteps([
      { ...step(1, 'Structural check', 0), node_id: 'B' },
      { ...step(2, 'Semantic check', 1), node_id: 'C' },
    ]);
    const linked = linkNodes(steps, [
      { label: 'Run the checks', nodeId: 'C' },
      { label: 'Structural check', nodeId: 'B' },
      { label: 'Show issues', nodeId: 'E' },
    ]);
    expect(linked.map((l) => l?.number)).toEqual([2, 1, undefined]);
  });

  it('does not link by name a node whose id a step already took', () => {
    const steps = numberedSteps([
      { ...step(1, 'Check', 0), node_id: 'B' },
      { ...step(2, 'Review', 1), node_id: null },
    ]);
    const linked = linkNodes(steps, [
      { label: 'Review', nodeId: 'B' },
      { label: 'Review', nodeId: 'X' },
    ]);
    expect(linked.map((l) => l?.number)).toEqual([1, 2]);
  });

  it('falls back to the name for steps without a node id', () => {
    const steps = numberedSteps([step(1, 'Generate questions', 0)]);
    expect(linkNodes(steps, [{ label: 'Generate questions', nodeId: 'B' }])[0]?.number).toBe(1);
  });

  it('ignores a node id that two steps share', () => {
    const steps = numberedSteps([
      { ...step(1, 'One', 0), node_id: 'B' },
      { ...step(2, 'Two', 1), node_id: 'B' },
    ]);
    expect(linkNodes(steps, [{ label: 'Other', nodeId: 'B' }])[0]).toBeUndefined();
  });
});

describe('nodeLabel', () => {
  const node = (markup: string): Element => {
    const holder = document.createElementNS('http://www.w3.org/2000/svg', 'g');
    holder.innerHTML = markup;
    return holder;
  };

  it('reads an HTML label', () => {
    expect(nodeLabel(node('<foreignObject><span class="nodeLabel">Verify issues</span></foreignObject>'))).toBe('Verify issues');
  });

  it('joins the tspan lines of an SVG text label with a space', () => {
    expect(nodeLabel(node('<text><tspan>Instructor starts</tspan><tspan>check</tspan></text>'))).toBe('Instructor starts check');
  });

  it('is empty for a node without a label', () => {
    expect(nodeLabel(node('<rect/>'))).toBe('');
  });
});
