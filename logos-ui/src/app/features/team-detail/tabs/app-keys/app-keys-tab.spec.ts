import { TestBed } from '@angular/core/testing';

import { TeamApiKey, TeamDetail } from '../../../../shared/models/team.model';
import { TeamManagementService } from '../../../../core/services/team-management.service';
import { AppKeysTabComponent } from './app-keys-tab';

describe('AppKeysTabComponent', () => {
  const createApiKey = vi.fn();

  const makeKey = (id: number, name = `key-${id}`, environment_type = 'production'): TeamApiKey => ({
    id,
    name,
    key_type: 'application',
    environment: 'production',
    environment_type,
    monthly_budget_micro_cents: null,
    cloud_rpm_limit: null,
    cloud_tpm_limit: null,
    local_rpm_limit: null,
    local_tpm_limit: null,
  });

  function setup(): { component: AppKeysTabComponent } {
    const component = TestBed.runInInjectionContext(() => new AppKeysTabComponent());
    component.canEdit = true;
    component.teamId = 7;
    component.apiKeys = [makeKey(1, 'b-prod'), makeKey(2, 'a-dev', 'development'), makeKey(3, 'a-prod')];
    return { component };
  }

  beforeEach(() => {
    vi.clearAllMocks();
    TestBed.configureTestingModule({
      providers: [{ provide: TeamManagementService, useValue: { createApiKey } }],
    });
  });

  it('lists keys by environment type, then by name', () => {
    const { component } = setup();
    expect(component.orderedKeys().map((k) => k.id)).toEqual([3, 1, 2]);
  });

  it('recomputes the list when the parent replaces the keys', () => {
    const { component } = setup();
    component.apiKeys = [makeKey(9)];
    expect(component.orderedKeys().map((k) => k.id)).toEqual([9]);
  });

  describe('create dialog', () => {
    it('starts with an empty environment name and the development type', () => {
      const { component } = setup();
      expect(component.cEnv()).toBe('');
      expect(component.cEnvType()).toBe('development');
    });

    it('sends the free-text name and the chosen type, and names the key after the name', async () => {
      const { component } = setup();
      createApiKey.mockResolvedValue({ id: 99, key_value: 'lg-x' });
      component.team = { id: 7, name: 'chair' } as never;
      component.cEnv.set('  staging-eu ');
      component.cEnvType.set('test');

      await component.submitCreate();

      expect(createApiKey).toHaveBeenCalledWith(
        7,
        expect.objectContaining({ name: 'chair-staging-eu', environment: 'staging-eu', environment_type: 'test' }),
      );
    });

    it('sends no key name when the environment name is blank, so the server generates both', async () => {
      createApiKey.mockResolvedValue({ id: 99, key_value: 'lg-x', name: 'team-test-2', environment: 'test-2' });
      const { component } = setup();
      component.cEnv.set('   ');
      component.cEnvType.set('test');

      await component.submitCreate();

      expect(createApiKey).toHaveBeenCalledTimes(1);
      const payload = createApiKey.mock.calls[0][1];
      expect(payload.environment).toBe('');
      expect(payload.environment_type).toBe('test');
      expect('name' in payload).toBe(false);
    });
  });

  it('labels the environment type of a key, falling back to its name for older keys', () => {
    const { component } = setup();
    expect(component.environmentTypeLabel({ ...makeKey(5), environment_type: 'test' })).toBe('Test');
    expect(component.environmentTypeLabel({ ...makeKey(6), environment_type: undefined, environment: 'prod' })).toBe('Production');
    expect(component.environmentTypeLabel({ ...makeKey(7), environment_type: undefined, environment: 'staging-eu' })).toBe('Other');
  });
});

describe('AppKeysTabComponent key creation', () => {
  const createApiKey = vi.fn();

  beforeEach(() => {
    vi.clearAllMocks();
    createApiKey.mockResolvedValue({ id: 42, key_value: 'lg-test' });
    TestBed.configureTestingModule({
      providers: [{ provide: TeamManagementService, useValue: { createApiKey } }],
    });
  });

  function component(): AppKeysTabComponent {
    const tab = TestBed.runInInjectionContext(() => new AppKeysTabComponent());
    tab.teamId = 7;
    tab.team = { name: 'alpha' } as TeamDetail;
    return tab;
  }

  it('sends typed budgets and limits, accepting a decimal comma', async () => {
    const tab = component();
    tab.cEnv.set('prod');
    tab.cBudget.set(' 12,5 ');
    tab.cCloudRpm.set('60');
    tab.cCloudTpm.set('10000');
    tab.cLocalRpm.set('5');
    tab.cLocalTpm.set('2000');

    await tab.submitCreate();

    expect(createApiKey).toHaveBeenCalledWith(
      7,
      expect.objectContaining({
        name: 'alpha-prod',
        settings: {
          budget_limit_micro_cents: 1_250_000_000,
          cloud_rpm_limit: 60,
          cloud_tpm_limit: 10000,
          local_rpm_limit: 5,
          local_tpm_limit: 2000,
        },
      }),
    );
  });

  it('shows the inherited amount even when the team default changes to zero', () => {
    const tab = component();
    expect(tab.defaultBudgetPlaceholder()).toContain('Unlimited');
    tab.team = { ...tab.team!, default_monthly_budget_micro_cents: 0 };
    expect(tab.defaultBudgetPlaceholder()).toBe('Team default: $0.00');
  });

  it('keeps an explicit zero budget when opening the newly created key', async () => {
    const tab = component();
    tab.cBudget.set('0');
    await tab.submitCreate();
    expect(createApiKey.mock.calls[0][1].settings.budget_limit_micro_cents).toBe(0);
    expect(tab.selectedKey()?.settings?.budget_limit_micro_cents).toBe(0);
  });

  it.each(['-1', '12ab', '0.000000001'])('rejects invalid budgets (%s) before creating the key', async (value) => {
    const tab = component();
    tab.cBudget.set(value);
    await tab.submitCreate();
    expect(createApiKey).not.toHaveBeenCalled();
    expect(tab.createError()).toContain('monthly budget');
  });

  it('inherits the team defaults for a blank budget and unset or invalid rate limits', async () => {
    const tab = component();
    tab.cBudget.set(' ');
    tab.cCloudRpm.set('');
    tab.cCloudTpm.set('0');
    tab.cLocalRpm.set('abc');
    tab.cLocalTpm.set('-3');

    await tab.submitCreate();

    expect(createApiKey.mock.calls[0][1].settings).toEqual({
      budget_limit_micro_cents: null,
      cloud_rpm_limit: null,
      cloud_tpm_limit: null,
      local_rpm_limit: null,
      local_tpm_limit: null,
    });
  });
});
