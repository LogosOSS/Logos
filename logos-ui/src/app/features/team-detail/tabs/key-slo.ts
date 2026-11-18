/**
 * The three SLO tiers a workflow step can carry. The orchestrator queue takes
 * its tier from the confirmed SLO of the step a request's tag names.
 */
export type KeySlo = 'ux-critical' | 'ux-high-prio' | 'ux-background';

export interface SloOption {
  value: KeySlo;
  label: string;
  /** What the tier promises, shown as the select's tooltip. */
  hint: string;
}

export const SLO_OPTIONS: readonly SloOption[] = [
  {
    value: 'ux-critical',
    label: 'ux-critical',
    hint: 'A user is waiting — traffic enters the high-priority queue and is served ahead of lower tiers.',
  },
  {
    value: 'ux-high-prio',
    label: 'ux-high-prio',
    hint: 'Asynchronous work — minutes are fine, but it should not wait on idle capacity.',
  },
  {
    value: 'ux-background',
    label: 'ux-background',
    hint: 'Overnight work — runs whenever there are idle GPUs to fill.',
  },
] as const;

export function sloLabel(slo: KeySlo): string {
  return SLO_OPTIONS.find((o) => o.value === slo)?.label ?? slo;
}
