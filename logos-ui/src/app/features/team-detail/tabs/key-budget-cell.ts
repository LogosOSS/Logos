import { Component, computed, input } from '@angular/core';
import { TeamApiKey } from '../../../shared/models/team.model';
import { formatBudget } from './budget';

@Component({
  selector: 'app-key-budget-cell',
  template: `
    @let limit = keyLimit() ?? defaultBudget();
    @let used = key().used_micro_cents ?? 0;
    @let percent = percentage(used, limit);
    @if (percent != null) {
      <div class="budget-bar-track">
        <div class="budget-bar-fill" [style.width.%]="percent" [class.warn]="percent >= 90"></div>
      </div>
    }
    <span [title]="keyLimit() == null ? 'Team default' : 'Key limit'">
      {{ formatBudget(used) }} / {{ limit == null ? 'Unlimited' : formatBudget(limit) }}
    </span>
  `,
  styles: `
    :host {
      display: flex;
      flex-direction: column;
      gap: 5px;
      min-width: 0;
      font-size: var(--font-size-sm);
      font-variant-numeric: tabular-nums;
      white-space: normal;
    }

    .budget-bar-track {
      height: 6px;
      border-radius: 8px;
      background: rgb(var(--color-primary-400) / var(--opacity-strong));
      overflow: hidden;
    }

    .budget-bar-fill {
      height: 100%;
      border-radius: 8px;
      background: rgb(var(--color-primary-500));
      transition: width 0.3s ease;
    }

    .budget-bar-fill.warn {
      background: rgb(var(--color-error));
    }
  `,
})
export class KeyBudgetCellComponent {
  readonly key = input.required<TeamApiKey>();
  readonly defaultBudget = input<number | null>();
  readonly formatBudget = formatBudget;
  readonly keyLimit = computed(() => {
    const key = this.key();
    const override = key.settings?.budget_limit_micro_cents;
    if (override != null && override >= 0) return override;
    const limit = key.monthly_budget_micro_cents;
    return limit != null && limit >= 0 ? limit : null;
  });

  percentage(used: number, limit: number | null | undefined): number | null {
    return limit != null && limit > 0 ? Math.min((used / limit) * 100, 100) : null;
  }
}
