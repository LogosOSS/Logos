import { TestBed } from '@angular/core/testing';
import { OverviewTabComponent } from './overview-tab';

describe('Team budget overview', () => {
  function render(memberLimit: number | null, defaultLimit: number | null): HTMLElement {
    const fixture = TestBed.createComponent(OverviewTabComponent);
    fixture.componentRef.setInput('team', {
      team_monthly_budget_micro_cents: memberLimit,
      budget_used_micro_cents: 100_000_000,
      default_monthly_budget_micro_cents: defaultLimit,
    });
    fixture.detectChanges();
    return fixture.nativeElement;
  }

  it('shows existing spend against a zero member limit without an empty progress bar', () => {
    const page = render(0, null);
    const panel = page.querySelector('.panel')!;
    expect(panel.textContent).toContain('$1.00 spent · $0.00 limit');
    expect(panel.textContent).toContain('Permitted local models remain available');
    expect(panel.textContent).not.toMatch(/unlimited|no limit|%/i);
    expect(panel.querySelector('.bar-track')).toBeNull();
    expect(page.querySelector('.limit-value')?.textContent?.trim()).toBe('Unlimited');
  });

  it('distinguishes an unlimited member budget from a zero default key limit', () => {
    const page = render(null, 0);
    expect(page.querySelector('.panel')?.textContent).toContain('Unlimited member budget');
    expect(page.querySelector('.limit-value')?.textContent?.trim()).toBe('$0.00');
  });

  it('shows the usage percentage for a positive limit and preserves sub-cent budgets', () => {
    const page = render(400_000_000, 1);
    expect(page.querySelector('.bar-pct')?.textContent).toContain('25% used');
    expect(page.querySelector('.limit-value')?.textContent?.trim()).toBe('$0.00000001');
  });
});
