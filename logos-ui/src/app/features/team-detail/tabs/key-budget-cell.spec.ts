import { TestBed } from '@angular/core/testing';
import { KeyBudgetCellComponent } from './key-budget-cell';

describe('Member and application key budgets', () => {
  function render(override: number | null, defaultBudget: number | null): HTMLElement {
    const fixture = TestBed.createComponent(KeyBudgetCellComponent);
    fixture.componentRef.setInput('key', {
      settings: { budget_limit_micro_cents: override },
      used_micro_cents: 100_000_000,
    });
    fixture.componentRef.setInput('defaultBudget', defaultBudget);
    fixture.detectChanges();
    return fixture.nativeElement;
  }

  it('shows a zero override even when the team default is positive', () => {
    const cell = render(0, 200_000_000);
    expect(cell.textContent?.trim()).toBe('$1.00 / $0.00');
    expect(cell.querySelector('.budget-bar-track')).toBeNull();
  });

  it('inherits a zero team default for a key without its own limit', () => {
    const cell = render(null, 0);
    expect(cell.textContent?.trim()).toBe('$1.00 / $0.00');
    expect(cell.querySelector('.budget-bar-track')).toBeNull();
  });

  it('uses the key limit for progress even if the team default is zero', () => {
    const cell = render(200_000_000, 0);
    expect(cell.textContent?.trim()).toBe('$1.00 / $2.00');
    expect(cell.querySelector<HTMLElement>('.budget-bar-fill')?.style.width).toBe('50%');
  });

  it('only shows unlimited if both limits are unset', () => {
    expect(render(null, null).textContent?.trim()).toBe('$1.00 / Unlimited');
  });
});
