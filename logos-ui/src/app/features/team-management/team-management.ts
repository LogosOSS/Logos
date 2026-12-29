import {
  Component,
  computed,
  inject,
  signal,
  OnInit,
  effect,
  ChangeDetectionStrategy,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import { Router } from '@angular/router';
import { ModalFormComponent } from '../../shared/components/modal/modal-form/modal-form';
import { ModalConfirmComponent } from '../../shared/components/modal/modal-confirm/modal-confirm';
import { AuthService } from '../../core/auth/services/auth.service';
import { TeamManagementService } from '../../core/services/team-management.service';
import { Team, AdminUser, TEAM_PRIVACY, TEAM_PRIVACY_OPTIONS, TeamPrivacy } from '../../shared/models/team.model';
import { AppSelectOption, SelectComponent } from '../../shared/components/select/select';
import { SearchInputComponent } from '../../shared/components/search-input/search-input';
import { DataTableComponent } from '../../shared/components/data-table/data-table';
import { ErrorMessageComponent } from '../../shared/components/error-message/error-message';
import { IconTileComponent } from '../../shared/components/icon-tile/icon-tile';
import { userDisplayName, userMatchesQuery } from '../../shared/utils/user-display';
import { errorDetail } from '../../shared/utils/error-detail';

@Component({
  selector: 'app-team-management',
  standalone: true,
  imports: [
    FormsModule,
    SelectComponent,
    ModalFormComponent,
    ModalConfirmComponent,
    SearchInputComponent,
    DataTableComponent,
    ErrorMessageComponent,
    IconTileComponent,
  ],
  templateUrl: './team-management.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './team-management.scss',
})
export class TeamManagement implements OnInit {
  private static readonly PRIORITY_COLUMN = 4;

  private auth = inject(AuthService);
  private router = inject(Router);
  private teamService = inject(TeamManagementService);

  // ── List state ──────────────────────────────────────────────────────────
  teams = signal<Team[]>([]);
  loading = signal(true);
  search = signal('');
  loadError = signal(false);

  // ── Admin users (for create modal owner picker) ─────────────────────────
  adminUsers = signal<AdminUser[]>([]);

  // ── Delete modal ────────────────────────────────────────────────────────
  deleteTarget = signal<Team | null>(null);
  deleteLoading = signal(false);
  deleteError = signal(false);

  // ── Create modal ────────────────────────────────────────────────────────
  createOpen = signal(false);
  createName = signal('');
  createOwnerIds = signal<number[]>([]);
  ownerSearch = signal('');
  readonly filteredOwners = computed(() => this.adminUsers().filter(user => userMatchesQuery(user, this.ownerSearch())));
  readonly privacyLabels = TEAM_PRIVACY;
  readonly privacyOptions = TEAM_PRIVACY_OPTIONS;
  readonly privacySelectOptions: AppSelectOption[] = [
    { value: '', label: 'Choose where requests can be processed', disabled: true },
    ...TEAM_PRIVACY_OPTIONS.map(([value, label]): AppSelectOption => ({ value, label })),
  ];
  createPrivacy = signal<TeamPrivacy | ''>('');
  createLoading = signal(false);
  createError = signal('');

  // ── Team queue priority (logos_admin only) ──────────────────────────────
  /** Team ids with a priority PATCH in flight, one entry per team so
   *  overlapping saves on different rows don't unlock each other's
   *  selectors. */
  prioritySaving = signal<Set<number>>(new Set());
  priorityError = signal('');

  // ── Computed ─────────────────────────────────────────────────────────────
  isLogosAdmin = computed(() => this.auth.currentUser()?.role === 'logos_admin');
  isAppAdmin = computed(() => this.auth.currentUser()?.role === 'app_admin');
  canCreateTeam = computed(() => this.isLogosAdmin() || this.isAppAdmin());

  /** Column of the team table that sorts it (index into the table columns); the default is PRIORITY. */
  sortColumn = signal(TeamManagement.PRIORITY_COLUMN);
  sortDirection = signal<'asc' | 'desc'>('desc');
  readonly sortableColumns = [0, 1, 2, 3, 4];

  toggleSort(column: number): void {
    if (this.sortColumn() === column) {
      this.sortDirection.update((d) => (d === 'asc' ? 'desc' : 'asc'));
      return;
    }
    this.sortColumn.set(column);
    // Counts and priority read best highest first; names read best A to Z.
    this.sortDirection.set(column >= 2 ? 'desc' : 'asc');
  }

  filteredTeams = computed(() => {
    let list = this.teams();
    if (this.isAppAdmin()) {
      list = list.filter((t) => t.is_caller_owner);
    }
    const q = this.search().toLowerCase().trim();
    if (q) {
      list = list.filter(
        (t) =>
          t.name.toLowerCase().includes(q) ||
          t.owners?.some((o) => userMatchesQuery(o, q)),
      );
    }
    const column = this.sortColumn();
    const sign = this.sortDirection() === 'asc' ? 1 : -1;
    const byName = (a: Team, b: Team) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' });
    const compare = (a: Team, b: Team): number => {
      switch (column) {
        case 0:
          return byName(a, b);
        case 1:
          return this.ownersText(a).localeCompare(this.ownersText(b), undefined, { sensitivity: 'base' });
        case 2:
          return a.member_count - b.member_count;
        case 3:
          return a.model_count - b.model_count;
        default:
          return this.effectivePriority(a) - this.effectivePriority(b);
      }
    };
    return [...list].sort((a, b) => sign * compare(a, b) || byName(a, b));
  });

  /** An unset priority is queued as Normal (5). */
  private effectivePriority(team: Team): number {
    return team.priority ?? 5;
  }

  private ownersText(team: Team): string {
    return team.owners?.length ? team.owners.map((o) => userDisplayName(o)).join(', ') : '';
  }

  createValid = computed(() => this.createName().trim().length > 0 && !!this.createPrivacy());

  constructor() {
    effect(() => {
      if (this.canCreateTeam()) {
        void this.fetchAdminUsers();
      }
    });
  }

  ngOnInit(): void {
    void this.fetchTeams();
  }

  // ── Data fetching ─────────────────────────────────────────────────────────
  async fetchTeams(): Promise<void> {
    this.loading.set(true);
    this.loadError.set(false);
    try {
      const teams = await this.teamService.getTeams();
      this.teams.set(teams);
    } catch {
      this.loadError.set(true);
    } finally {
      this.loading.set(false);
    }
  }

  async fetchAdminUsers(): Promise<void> {
    try {
      const users = await this.teamService.getAdminUsers();
      this.adminUsers.set(users);
    } catch {
      // silently ignore
    }
  }

  // ── Helpers ───────────────────────────────────────────────────────────────
  ownerNames(team: Team): string {
    return team.owners?.length ? team.owners.map((o) => userDisplayName(o)).join(', ') : '-';
  }

  displayName(u: AdminUser): string {
    return userDisplayName(u);
  }

  formatLimit(value: number | null): string {
    return value !== null ? value.toLocaleString() : '-';
  }

  toggleOwner(id: number): void {
    const current = this.createOwnerIds();
    if (current.includes(id)) {
      this.createOwnerIds.set(current.filter((x) => x !== id));
    } else {
      this.createOwnerIds.set([...current, id]);
    }
  }

  isOwnerSelected(id: number): boolean {
    return this.createOwnerIds().includes(id);
  }

  viewPermissionHistory(id: number): void {
    this.router.navigate(['/audit-log'], { queryParams: { team_id: id } });
  }

  navigateToTeam(id: number): void {
    this.router.navigate(['/teams', id]);
  }

  // ── Team queue priority ─────────────────────────────────────────────────
  /** Select options: Default (unset, queued as 5) plus every value the API accepts (1–10),
   *  with Low and High annotating 1 and 10. */
  readonly priorityOptions: { value: string; label: string }[] = [
    { value: '', label: 'Default (5)' },
    ...Array.from({ length: 10 }, (_, i): { value: string; label: string } => {
      const v = i + 1;
      const bucket: Record<number, string> = { 1: 'Low', 10: 'High' };
      return { value: String(v), label: bucket[v] ? `${bucket[v]} (${v})` : String(v) };
    }),
  ];

  priorityLabel(team: Team): string {
    if (team.priority === null || team.priority === undefined) return 'Default (5)';
    const known: Record<number, string> = { 1: 'Low', 10: 'High' };
    return known[team.priority] ?? String(team.priority);
  }

  /** The option value (a string, matching `priorityOptions`) currently
   *  selected for the team's priority; '' = Default/unset. Selection is
   *  expressed on the <option> via [selected], not as [value] on the
   *  <select> — a [value] binding on the <select> is applied before the @for
   *  has produced any <option>, so the browser drops it and the select falls
   *  back to the first option (Default) on every render, e.g. after a reload. */
  priorityValue(team: Team): string {
    return team.priority === null || team.priority === undefined ? '' : String(team.priority);
  }

  /** Optimistic select change: rolls back and reports if the PATCH fails. */
  async changeTeamPriority(team: Team, value: string): Promise<void> {
    const priority = value === '' ? null : Number(value);
    const previous = team.priority;
    this.priorityError.set('');
    this.teams.update((list) => list.map((t) => (t.id === team.id ? { ...t, priority } : t)));
    this.prioritySaving.update((saving) => new Set(saving).add(team.id));
    try {
      await this.teamService.updateTeamPriority(team.id, priority);
    } catch {
      this.teams.update((list) => list.map((t) => (t.id === team.id ? { ...t, priority: previous } : t)));
      this.priorityError.set(`Failed to update the queue priority of '${team.name}'.`);
    } finally {
      // Unlock only this team's selector — other rows may still be saving.
      this.prioritySaving.update((saving) => {
        const next = new Set(saving);
        next.delete(team.id);
        return next;
      });
    }
  }

  // ── Delete flow ───────────────────────────────────────────────────────────
  openDeleteDialog(team: Team): void {
    this.deleteTarget.set(team);
    this.deleteError.set(false);
  }

  closeDeleteDialog(): void {
    if (this.deleteLoading()) return;
    this.deleteTarget.set(null);
    this.deleteError.set(false);
  }

  async confirmDelete(): Promise<void> {
    const target = this.deleteTarget();
    if (!target || this.deleteLoading()) return;
    this.deleteLoading.set(true);
    this.deleteError.set(false);
    try {
      await this.teamService.deleteTeam(target.id);
      // Membership changes flip nav visibility (Shell), so sync our own user.
      if (this.auth.currentUser()?.teams.some((t) => t.id === target.id) ?? false) void this.auth.refreshUser();
      this.teams.update((list) => list.filter((t) => t.id !== target.id));
      this.deleteTarget.set(null);
    } catch {
      this.deleteError.set(true);
    } finally {
      this.deleteLoading.set(false);
    }
  }

  // ── Create flow ───────────────────────────────────────────────────────────
  openCreateDialog(): void {
    this.createName.set('');
    this.createOwnerIds.set([]);
    this.ownerSearch.set('');
    this.createPrivacy.set('');
    this.createError.set('');
    this.createOpen.set(true);
  }

  closeCreateDialog(): void {
    if (this.createLoading()) return;
    this.createOpen.set(false);
  }

  async submitCreate(): Promise<void> {
    if (!this.createValid() || this.createLoading()) return;
    this.createLoading.set(true);
    this.createError.set('');
    try {
      const privacy = this.createPrivacy();
      if (!privacy) return;
      const team = await this.teamService.createTeam(
        this.createName().trim(),
        this.createOwnerIds(),
        privacy,
      );
      // Membership changes flip nav visibility (Shell), so sync our own user.
      const selfId = this.auth.currentUser()?.user_id;
      if (selfId !== undefined && this.createOwnerIds().includes(selfId)) void this.auth.refreshUser();
      this.createOpen.set(false);
      this.router.navigate(['/teams', team.id]);
    } catch (err) {
      this.createError.set(errorDetail(err) ?? 'Failed to create team, please try again.');
    } finally {
      this.createLoading.set(false);
    }
  }
}
