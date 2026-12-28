import { Component, Input, ChangeDetectionStrategy } from '@angular/core';
import { TeamDetail, TeamMember, TeamApiKey, TEAM_PRIVACY_DETAIL, TEAM_PRIVACY_SHORT } from '../../../../shared/models/team.model';
import { formatBudget } from '../budget';

@Component({
  selector: 'app-overview-tab',
  standalone: true,
  imports: [],
  templateUrl: './overview-tab.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './overview-tab.scss',
})
export class OverviewTabComponent {
  @Input() team!: TeamDetail;
  @Input() members: TeamMember[] = [];
  @Input() apiKeys: TeamApiKey[] = [];
  @Input() modelCount = 0;

  readonly privacyShort = TEAM_PRIVACY_SHORT;
  readonly privacyDetail = TEAM_PRIVACY_DETAIL;

  get ownerCount(): number {
    return this.members.filter((m) => m.is_owner).length;
  }

  get memberCount(): number {
    return this.members.filter((m) => !m.is_owner).length;
  }

  get budgetPct(): number {
    const limit = this.team.team_monthly_budget_micro_cents;
    const used = this.team.budget_used_micro_cents ?? 0;
    if (limit == null || limit <= 0) return 0;
    return Math.min((used / limit) * 100, 100);
  }

  get budgetBarColor(): string {
    return this.budgetPct >= 90 ? 'rgb(var(--color-error))' : 'rgb(var(--color-primary-500))';
  }

  formatDollars(mc: number | null): string {
    return mc == null ? '-' : formatBudget(mc);
  }

  formatRate(v: number | null): string {
    if (v === null || v === undefined) return '∞';
    if (v >= 1000) return `${(v / 1000).toFixed(0)}k`;
    return `${v}`;
  }
}
