import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { TestBed } from '@angular/core/testing';

import { TeamManagementService } from '../../../../core/services/team-management.service';
import { TeamDetail } from '../../../../shared/models/team.model';
import { budgetAmount, parseBudgetAmount } from '../budget';
import { SettingsTabComponent } from './settings-tab';

function teamDetail(overrides: Partial<TeamDetail> = {}): TeamDetail {
  return {
    id: 7,
    name: 'iOS',
    is_caller_owner: true,
    team_monthly_budget_micro_cents: null,
    budget_used_micro_cents: 0,
    default_monthly_budget_micro_cents: null,
    default_cloud_rpm_limit: 5,
    default_cloud_tpm_limit: 10000,
    default_local_rpm_limit: 5,
    default_local_tpm_limit: 10000,
    priority: null,
    managed: false,
    privacy_scope: 'LOCAL',
    keycloak_group: null,
    show_on_public_stats: false,
    public_category: null,
    ...overrides,
  };
}

describe('parseBudgetAmount', () => {
  it('preserves fractional cents when a budget is reopened', () => {
    for (const mc of [0, 1, 200, 1_234_567_890]) {
      expect(parseBudgetAmount(budgetAmount(mc))).toBe(mc);
    }
  });

  it('reads a dollar amount as micro-cents', () => {
    expect(parseBudgetAmount('0')).toBe(0);
    expect(parseBudgetAmount('12.50')).toBe(1_250_000_000);
    expect(parseBudgetAmount('12,5')).toBe(1_250_000_000);
  });

  it('rejects anything that is not a complete non-negative amount', () => {
    for (const input of ['', '   ', '0.000000001', 'abc', '12abc', '-5', '1.2.3', '$5', '9'.repeat(310)]) {
      expect(parseBudgetAmount(input)).toBeUndefined();
    }
  });
});

describe('SettingsTabComponent privacy', () => {
  beforeEach(() => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting()] });
  });
  afterEach(() => TestBed.inject(HttpTestingController).verify());

  function setup(canManagePrivacy: boolean) {
    const fixture = TestBed.createComponent(SettingsTabComponent);
    fixture.componentRef.setInput('team', teamDetail({ privacy_scope: 'WORLDWIDE' }));
    fixture.componentRef.setInput('canManagePrivacy', canManagePrivacy);
    fixture.componentInstance.teamId = 7;
    fixture.detectChanges();
    return fixture;
  }

  it('saves the selected scope exactly once and refreshes the permission catalog', async () => {
    const fixture = setup(true);
    const component = fixture.componentInstance;
    const refreshed = vi.spyOn(component.refresh, 'emit');
    const select: HTMLSelectElement = fixture.nativeElement.querySelector('#s-privacy');
    expect(select.value).toBe('WORLDWIDE');
    await component.savePrivacy();
    select.value = 'EU';
    select.dispatchEvent(new Event('change'));
    const saving = component.savePrivacy();
    await component.savePrivacy();
    const request = TestBed.inject(HttpTestingController).expectOne({ method: 'PATCH', url: '/api/teams/7/privacy' });
    expect(request.request.body).toEqual({ privacy_scope: 'EU' });
    expect(refreshed).not.toHaveBeenCalled();
    request.flush(null);
    await saving;
    expect(refreshed).toHaveBeenCalledOnce();
    expect(component.privacySaving()).toBe(false);
  });

  it('keeps the draft available for retry when the server rejects a privacy change', async () => {
    const component = setup(true).componentInstance;
    const refreshed = vi.spyOn(component.refresh, 'emit');
    component.privacy.set('LOCAL');
    const saving = component.savePrivacy();
    TestBed.inject(HttpTestingController).expectOne('/api/teams/7/privacy')
      .flush({ detail: 'Administrator required' }, { status: 403, statusText: 'Forbidden' });
    await saving;
    expect(component.privacyError()).toBe('Administrator required');
    expect(component.privacySaving()).toBe(false);
    expect(component.privacy()).toBe('LOCAL');
    expect(refreshed).not.toHaveBeenCalled();
  });

  it('shows the saved scope read-only to a viewer without privacy management rights', async () => {
    const fixture = setup(false);
    const select: HTMLSelectElement = fixture.nativeElement.querySelector('#s-privacy');
    expect(select.disabled).toBe(true);
    expect(select.value).toBe('WORLDWIDE');
    fixture.componentInstance.privacy.set('EU');
    await fixture.componentInstance.savePrivacy();
    TestBed.inject(HttpTestingController).expectNone('/api/teams/7/privacy');
  });
});

describe('SettingsTabComponent provider budgets', () => {
  const upsertTeamProviderBudget = vi.fn();

  beforeEach(() => {
    vi.clearAllMocks();
    upsertTeamProviderBudget.mockResolvedValue({});
    TestBed.configureTestingModule({
      providers: [
        {
          provide: TeamManagementService,
          useValue: {
            upsertTeamProviderBudget,
            getTeamProviderBudgets: vi.fn().mockResolvedValue([]),
            getAllProviders: vi.fn().mockResolvedValue([]),
          },
        },
      ],
    });
  });

  function create(): SettingsTabComponent {
    const component = TestBed.createComponent(SettingsTabComponent).componentInstance;
    component.teamId = 7;
    component.canEdit = true;
    component.newProviderId.set('3');
    return component;
  }

  it('does not save an invalid cap as unlimited', async () => {
    const component = create();
    component.newProviderBudget.amount.set('abc');

    await component.addProviderBudget();

    expect(upsertTeamProviderBudget).not.toHaveBeenCalled();
    expect(component.providerBudgetError()).toContain('dollar amount');
  });

  it('requires an explicit choice to grant unlimited provider access', async () => {
    const component = create();
    await component.addProviderBudget();
    expect(upsertTeamProviderBudget).not.toHaveBeenCalled();
    component.newProviderBudget.unlimited.set(true);

    await component.addProviderBudget();

    expect(upsertTeamProviderBudget).toHaveBeenCalledWith(7, 3, null);
    expect(component.newProviderBudget.unlimited()).toBe(false);
  });

  it('keeps zero as the provider cap', async () => {
    const component = create();
    component.newProviderBudget.amount.set('0');
    await component.addProviderBudget();
    expect(upsertTeamProviderBudget).toHaveBeenCalledWith(7, 3, 0);
  });
});


describe('SettingsTabComponent independent saves', () => {
  const updateTeamLimits = vi.fn();
  const getPublicCategories = vi.fn();

  beforeEach(() => {
    vi.clearAllMocks();
    updateTeamLimits.mockResolvedValue(undefined);
    getPublicCategories.mockResolvedValue(['Research', 'Teaching']);
    TestBed.configureTestingModule({
      providers: [{
        provide: TeamManagementService,
        useValue: { updateTeamLimits, getPublicCategories },
      }],
    });
  });

  async function setup(overrides: Partial<TeamDetail> = {}) {
    const fixture = TestBed.createComponent(SettingsTabComponent);
    fixture.componentRef.setInput('team', teamDetail(overrides));
    fixture.componentRef.setInput('canEdit', true);
    // The public settings do not need the provider budget catalog.
    fixture.componentInstance.teamId = 7;
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it('lists every category without typing, plus Uncategorized', async () => {
    const fixture = await setup({ public_category: 'Teaching' });
    const select: HTMLSelectElement = fixture.nativeElement.querySelector('#s-public-category');
    expect(Array.from(select.options).map((option) => option.textContent?.trim()))
      .toEqual(['Uncategorized', 'Research', 'Teaching']);
    expect(select.value).toBe('Teaching');
  });

  it('saves public settings within their section without submitting or clearing budget drafts', async () => {
    const fixture = await setup();
    const component = fixture.componentInstance;
    component.teamBudget.amount.set('123');
    const refreshed = vi.spyOn(component.refresh, 'emit');
    const saved = vi.spyOn(component.settingsSaved, 'emit');
    const checkbox: HTMLInputElement = fixture.nativeElement.querySelector('#s-public-stats');
    checkbox.click();
    const select: HTMLSelectElement = fixture.nativeElement.querySelector('#s-public-category');
    select.value = 'Research';
    select.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    const save: HTMLButtonElement = Array.from((fixture.nativeElement as HTMLElement).querySelectorAll('button'))
      .find((button) => button.textContent?.includes('Save Public Stats')) as HTMLButtonElement;
    save.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(updateTeamLimits).toHaveBeenCalledExactlyOnceWith(7, {
      show_on_public_stats: true,
      public_category: 'Research',
    });
    expect(component.teamBudget.amount()).toBe('123');
    expect(refreshed).not.toHaveBeenCalled();
    expect(saved).toHaveBeenCalledWith({ show_on_public_stats: true, public_category: 'Research' });
    // The parent feeds its updated model back into this tab and later tab visits.
    fixture.componentRef.setInput('team', { ...component.team, show_on_public_stats: true, public_category: 'Research' });
    fixture.detectChanges();
    expect(component.teamBudget.amount()).toBe('123');
    expect(component.publicStatsChanged()).toBe(false);
    expect(fixture.nativeElement.textContent).toContain('Public stats settings saved.');
    expect(save.disabled).toBe(true);
  });

  it('only selects a new category after explicit creation, then persists it with the section save', async () => {
    const fixture = await setup();
    const component = fixture.componentInstance;
    const input: HTMLInputElement = fixture.nativeElement.querySelector('#s-new-public-category');
    input.value = '  Student projects  ';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(component.publicCategory()).toBe('');
    expect(updateTeamLimits).not.toHaveBeenCalled();
    const create: HTMLButtonElement = fixture.nativeElement.querySelector('.category-create');
    expect(create.textContent).toContain('Create');
    expect(create.textContent).toContain('Student projects');
    create.click();
    fixture.detectChanges();
    expect(component.publicCategory()).toBe('Student projects');
    expect(component.selectablePublicCategories()).toContain('Student projects');
    await component.savePublicStats();
    expect(updateTeamLimits).toHaveBeenCalledWith(7, {
      show_on_public_stats: false, public_category: 'Student projects',
    });
  });

  it('prevents blank, duplicate and overlong category creation', async () => {
    const { componentInstance: component } = await setup();
    for (const name of [' ', ' research ', 'x'.repeat(65)]) {
      component.newPublicCategory.set(name);
      expect(component.canCreatePublicCategory()).toBe(false);
      component.createPublicCategory();
      expect(component.publicCategory()).toBe('');
    }
  });

  it('clears a category by selecting Uncategorized', async () => {
    const fixture = await setup({ public_category: 'Research' });
    const select: HTMLSelectElement = fixture.nativeElement.querySelector('#s-public-category');
    select.value = '';
    select.dispatchEvent(new Event('change'));
    await fixture.componentInstance.savePublicStats();
    expect(updateTeamLimits).toHaveBeenCalledWith(7, {
      show_on_public_stats: false, public_category: '',
    });
  });

  it('keeps failed changes available for retry and reports the server error', async () => {
    const { componentInstance: component } = await setup();
    component.showOnPublicStats.set(true);
    updateTeamLimits.mockRejectedValueOnce({ error: { detail: 'Please retry later.' } });
    await component.savePublicStats();
    expect(component.publicStatsError()).toBe('Please retry later.');
    expect(component.publicStatsSuccess()).toBe(false);
    expect(component.publicStatsChanged()).toBe(true);
    await component.savePublicStats();
    expect(component.publicStatsError()).toBe('');
    expect(component.publicStatsSuccess()).toBe(true);
  });

  it('keeps public stats drafts unsaved when unrelated team fields change', async () => {
    const fixture = await setup();
    const component = fixture.componentInstance;
    component.showOnPublicStats.set(true);
    component.publicCategory.set('Research');
    fixture.componentRef.setInput('team', { ...component.team, team_monthly_budget_micro_cents: 500_000_000 });
    fixture.detectChanges();
    expect(component.teamBudget.amount()).toBe('5');
    expect(component.publicCategory()).toBe('Research');
    expect(component.showOnPublicStats()).toBe(true);
    expect(component.publicStatsChanged()).toBe(true);
  });

  it('does not submit twice while a public settings save is pending', async () => {
    const { componentInstance: component } = await setup();
    component.showOnPublicStats.set(true);
    let complete!: () => void;
    updateTeamLimits.mockReturnValueOnce(new Promise<void>((resolve) => { complete = resolve; }));
    const first = component.savePublicStats();
    await component.savePublicStats();
    expect(updateTeamLimits).toHaveBeenCalledTimes(1);
    expect(component.publicStatsLoading()).toBe(true);
    complete();
    await first;
    expect(component.publicStatsLoading()).toBe(false);
  });

  it('saves only the team budget from its own card and keeps the unsaved defaults', async () => {
    const fixture = await setup({ team_monthly_budget_micro_cents: 0, default_monthly_budget_micro_cents: 100_000_000 });
    const component = fixture.componentInstance;
    const input: HTMLInputElement = fixture.nativeElement.querySelector('#s-team-budget');
    const toggle: HTMLInputElement = fixture.nativeElement.querySelector('#s-team-budget-unlimited');
    const save = input.closest('.settings-card')!.querySelector('button')!;
    expect(input.value).toBe('0');
    expect(toggle.checked).toBe(false);
    expect(save.textContent).toContain('Save Team Limit');
    expect(save.disabled).toBe(true);
    component.defaultBudget.amount.set('4,5');
    component.cloudRpm.set('20');
    toggle.click();
    fixture.detectChanges();
    expect(input.disabled).toBe(true);
    expect(save.disabled).toBe(false);
    const saved = vi.spyOn(component.settingsSaved, 'emit');
    const refresh = vi.spyOn(component.refresh, 'emit');
    save.click();
    await fixture.whenStable();
    const patch = { team_monthly_budget_micro_cents: null };
    expect(updateTeamLimits).toHaveBeenCalledExactlyOnceWith(7, patch);
    expect(saved).toHaveBeenCalledExactlyOnceWith(patch);
    expect(refresh).not.toHaveBeenCalled();
    fixture.componentRef.setInput('team', { ...component.team, ...patch });
    fixture.detectChanges();
    expect(toggle.checked).toBe(true);
    expect(save.disabled).toBe(true);
    expect(component.defaultBudget.amount()).toBe('4,5');
    expect(component.cloudRpm()).toBe('20');
    expect(component.saveState.defaults()).toBe('idle');
    toggle.click();
    component.teamBudget.amount.set('12');
    fixture.detectChanges();
    const defaults = fixture.nativeElement.querySelector('#s-default-budget').closest('.settings-card').querySelector('button');
    expect(defaults.textContent).toContain('Save Default Limits');
    defaults.click();
    await fixture.whenStable();
    expect(updateTeamLimits).toHaveBeenLastCalledWith(7, {
      default_monthly_budget_micro_cents: 450_000_000, default_cloud_rpm_limit: 20,
    });
    expect(component.teamBudget.amount()).toBe('12');
  });

  it('requires an amount after deselecting Unlimited and saves zero as a limit', async () => {
    const fixture = await setup();
    const component = fixture.componentInstance;
    for (const section of ['team', 'defaults'] as const) {
      const field = section === 'team' ? 'team' : 'default';
      const toggle: HTMLInputElement = fixture.nativeElement.querySelector('#s-' + field + '-budget-unlimited');
      const input: HTMLInputElement = fixture.nativeElement.querySelector('#s-' + field + '-budget');
      expect(toggle.checked).toBe(true);
      expect(input.disabled).toBe(true);
      toggle.click();
      fixture.detectChanges();
      expect(input.disabled).toBe(false);
      for (const value of ['', '-1', '12bad']) {
        input.value = value;
        input.dispatchEvent(new Event('input'));
        expect(component.canSaveLimits(section)).toBe(false);
        await component.saveLimits(section);
      }
      expect(updateTeamLimits).not.toHaveBeenCalled();
      input.value = '0';
      input.dispatchEvent(new Event('input'));
      await component.saveLimits(section);
      expect(updateTeamLimits).toHaveBeenCalledExactlyOnceWith(7, { [field + '_monthly_budget_micro_cents']: 0 });
      updateTeamLimits.mockClear();
    }
  });

  it('keeps failed drafts and prevents duplicate and read-only saves', async () => {
    const fixture = await setup({ default_monthly_budget_micro_cents: 0 });
    const component = fixture.componentInstance;
    component.defaultBudget.unlimited.set(true);
    updateTeamLimits.mockRejectedValueOnce(new Error('Offline'));
    const pending = component.saveLimits('defaults');
    await component.saveLimits('defaults');
    await pending;
    expect(updateTeamLimits).toHaveBeenCalledTimes(1);
    expect(component.saveState.defaults()).toBe('error');
    expect(component.defaultBudget.unlimited()).toBe(true);
    await component.saveLimits('defaults');
    expect(updateTeamLimits).toHaveBeenLastCalledWith(7, { default_monthly_budget_micro_cents: null });
    expect(component.saveState.defaults()).toBe('saved');
    fixture.componentRef.setInput('canEdit', false);
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('#s-team-budget-unlimited').disabled).toBe(true);
    await component.saveLimits('defaults');
    expect(updateTeamLimits).toHaveBeenCalledTimes(2);
  });

  it('does not save public settings through a budget button', async () => {
    const { componentInstance: component } = await setup();
    component.showOnPublicStats.set(true);
    component.publicCategory.set('Research');
    component.teamBudget.unlimited.set(false);
    component.teamBudget.amount.set('5');
    await component.saveLimits('team');
    const payload = updateTeamLimits.mock.calls[0][1];
    expect(payload).not.toHaveProperty('show_on_public_stats');
    expect(payload).not.toHaveProperty('public_category');
  });

  it('reports category loading errors and allows retry before creating a category', async () => {
    getPublicCategories.mockRejectedValueOnce(new Error('Unavailable'));
    const fixture = await setup();
    const component = fixture.componentInstance;
    component.newPublicCategory.set('Teaching');
    expect(component.publicCategoriesError()).toContain('Failed to load');
    expect(component.canCreatePublicCategory()).toBe(false);
    expect(fixture.nativeElement.querySelector('#s-public-category').disabled).toBe(true);
    const retry: HTMLButtonElement = Array.from((fixture.nativeElement as HTMLElement).querySelectorAll('button'))
      .find((button) => button.textContent?.includes('Retry categories')) as HTMLButtonElement;
    retry.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(component.publicCategoriesError()).toBe('');
    expect(component.publicCategoryOptions()).toEqual(['Research', 'Teaching']);
  });

  it('does not save public settings for a read-only viewer', async () => {
    const fixture = await setup();
    const component = fixture.componentInstance;
    fixture.componentRef.setInput('canEdit', false);
    fixture.detectChanges();
    component.showOnPublicStats.set(true);
    await component.savePublicStats();
    expect(updateTeamLimits).not.toHaveBeenCalled();
    expect(fixture.nativeElement.querySelector('#s-public-stats').disabled).toBe(true);
    expect(fixture.nativeElement.querySelector('#s-new-public-category')).toBeNull();
  });
});
