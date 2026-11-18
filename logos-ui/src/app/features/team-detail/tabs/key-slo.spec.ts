import { SLO_OPTIONS, sloLabel } from './key-slo';

describe('SLO tiers', () => {
  it('offers exactly three tiers', () => {
    expect(SLO_OPTIONS.map((o) => o.value)).toEqual(['ux-critical', 'ux-high-prio', 'ux-background']);
  });

  it('describes queue behaviour for ux-critical, not model warmth', () => {
    const critical = SLO_OPTIONS.find((o) => o.value === 'ux-critical');
    expect(critical?.hint.toLowerCase()).toContain('queue');
    expect(critical?.hint.toLowerCase()).not.toContain('warm');
  });

  it('labels a tier by its value', () => {
    expect(sloLabel('ux-background')).toBe('ux-background');
  });
});
