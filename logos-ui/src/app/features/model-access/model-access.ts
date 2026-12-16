import {
  Component,
  computed,
  inject,
  signal,
  OnInit,
  ChangeDetectionStrategy,
} from '@angular/core';
import { ActivatedRoute, RouterModule } from '@angular/router';
import { ModelManagementService } from '../../core/services/model-management.service';
import { TeamManagementService } from '../../core/services/team-management.service';
import {
  ModelAccessResponse,
  TeamAccess,
  KeyAccess,
  ProviderGrant,
} from '../../shared/models/model-access.model';
import { DataTableComponent } from '../../shared/components/data-table/data-table';
import { ErrorMessageComponent } from '../../shared/components/error-message/error-message';
import { formatLastUsed as formatLastUsedLabel } from '../../shared/utils/date';

/**
 * Admin view for a single model: where it is hosted, and which teams /
 * custom-permission keys can reach it through manual or automatic grants.
 * Orphaned grants (model grant without any reachable
 * provider) are highlighted, and team-provider grants can be granted or
 * revoked right here by toggling a checkbox — each change is one atomic
 * backend operation that keeps the team's other grants.
 */
@Component({
  selector: 'app-model-access',
  standalone: true,
  imports: [RouterModule, DataTableComponent, ErrorMessageComponent],
  templateUrl: './model-access.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './model-access.scss',
})
export class ModelAccess implements OnInit {
  private route = inject(ActivatedRoute);
  private modelService = inject(ModelManagementService);
  private teamService = inject(TeamManagementService);

  access = signal<ModelAccessResponse | null>(null);
  loading = signal(true);
  loadError = signal(false);
  /** One grant toggle in flight; all checkboxes stay disabled meanwhile. */
  toggling = signal(false);
  rowError = signal<{ row: string; message: string } | null>(null);
  keySearch = signal('');
  readonly visibleKeys = computed(() => {
    const search = this.keySearch().trim().toLowerCase();
    return (this.access()?.api_keys ?? []).filter(
      (key) => !search || `${key.key_name} ${key.team_name ?? ''}`.toLowerCase().includes(search),
    );
  });

  /** Provider columns of the matrix, e.g. "Logos Mac1". */
  readonly providerColumns = computed(() =>
    this.access()?.providers.map((p) => p.name.toUpperCase()) ?? [],
  );

  /** One track column per hosting provider, plus the fixed columns. */
  readonly teamColumns = computed(() => [
    'TEAM',
    'ALL LOCAL',
    'MODEL',
    ...this.providerColumns(),
    'STATUS',
  ]);

  readonly keyColumns = computed(() => [
    'KEY',
    'TEAM',
    'ACTIVE',
    'MODEL',
    ...this.providerColumns(),
    'STATUS',
  ]);

  readonly teamGridCols = computed(() =>
    `190fr 100fr 70fr ${'100fr '.repeat(this.providerColumns().length)} 150fr`,
  );

  readonly keyGridCols = computed(() =>
    `220fr 160fr 80fr 90fr ${'90fr '.repeat(this.providerColumns().length).trim()} 150fr`,
  );

  ngOnInit(): void {
    const id = Number(this.route.snapshot.paramMap.get('id'));
    void this.load(id);
  }

  async load(modelId: number): Promise<void> {
    this.loading.set(true);
    this.loadError.set(false);
    try {
      this.access.set(await this.modelService.getModelAccess(modelId));
    } catch {
      this.loadError.set(true);
    } finally {
      this.loading.set(false);
    }
  }

  toggleProviderGrant(team: TeamAccess, grant: ProviderGrant, event: Event): void {
    this.resetCheckbox(event, grant.granted);
    if (!grant.eligible || grant.inherited_local) return;
    void this.save(`team-${team.team_id}`, () => grant.granted
      ? this.teamService.removeTeamProviderPermission(team.team_id, grant.provider_id)
      : this.teamService.addTeamProviderPermission(team.team_id, grant.provider_id));
  }

  toggleAllLocal(team: TeamAccess, event: Event): void {
    this.resetCheckbox(event, team.all_local_providers);
    void this.save(`team-${team.team_id}`,
      () => this.teamService.setTeamAllLocalProviders(team.team_id, !team.all_local_providers));
  }

  toggleModel(entry: TeamAccess | KeyAccess, event: Event): void {
    this.resetCheckbox(event, entry.model_grant);
    const model = this.access()?.model.id;
    if (model == null || !this.canToggleModel(entry)) return;
    if ('key_id' in entry) {
      void this.save(`key-${entry.key_id}`,
        () => this.teamService.setSingleKeyGrant(entry.key_id, 'model', model, !entry.model_grant));
    } else {
      void this.save(`team-${entry.team_id}`,
        () => this.teamService.setTeamModelGrant(entry.team_id, model, !entry.model_grant));
    }
  }

  toggleKeyProvider(key: KeyAccess, grant: ProviderGrant, event: Event): void {
    this.resetCheckbox(event, grant.granted);
    if (!grant.eligible || grant.reserved_blocked || grant.inherited_local || !key.is_active) return;
    void this.save(`key-${key.key_id}`,
      () => this.teamService.setSingleKeyGrant(key.key_id, 'provider', grant.provider_id, !grant.granted));
  }

  canToggleModel(entry: TeamAccess | KeyAccess): boolean {
    return (!('key_id' in entry) || entry.is_active)
      && (entry.model_grant || entry.provider_grants.some((grant) => grant.eligible && !grant.reserved_blocked));
  }

  privacyLabel(privacy: string | null): string {
    if (privacy === 'LOCAL') return 'Local only';
    if (privacy === 'EU') return 'EU only';
    return 'team privacy policy';
  }

  private resetCheckbox(event: Event, checked: boolean): void {
    (event.target as HTMLInputElement).checked = checked;
  }

  private async save(row: string, write: () => Promise<void>): Promise<void> {
    if (this.toggling()) return;
    this.toggling.set(true);
    this.rowError.set(null);
    try {
      await write();
      this.access.set(await this.modelService.getModelAccess(Number(this.route.snapshot.paramMap.get('id'))));
    } catch {
      this.rowError.set({ row, message: 'Could not confirm the update. Refresh before trying again.' });
    } finally {
      this.toggling.set(false);
    }
  }

  // ── Matrix helpers ───────────────────────────────────────────────────────
  /**
   * Model grant without any host-provider grant: can never route. Derived
   * from the grants themselves, NOT from effective_access — an inactive key
   * holds both grants (so it is not orphaned, just inactive), while
   * effective_access is false for it as well.
   */
  isOrphaned(entry: TeamAccess | KeyAccess): boolean {
    return this.hasModelAccessGrant(entry) && !entry.provider_grants.some((g) => g.granted);
  }

  /** Host-provider grant without a model or alias grant: secondary signal. */
  isProviderOnly(entry: TeamAccess | KeyAccess): boolean {
    return (
      !this.hasModelAccessGrant(entry) &&
      !entry.effective_access &&
      entry.provider_grants.some((g) => g.granted)
    );
  }

  /** Granted aliases that give the entry this model, for example "local-best". */
  aliasGrantsOf(entry: TeamAccess | KeyAccess): string[] {
    return entry.alias_grants ?? [];
  }

  /** A direct model grant or a grant on an alias that currently points at the model. */
  hasModelAccessGrant(entry: TeamAccess | KeyAccess): boolean {
    return entry.model_grant || this.aliasGrantsOf(entry).length > 0;
  }

  // ── Formatting ───────────────────────────────────────────────────────────
  formatLastUsed(iso: string | null | undefined): string {
    return formatLastUsedLabel(iso);
  }
}
