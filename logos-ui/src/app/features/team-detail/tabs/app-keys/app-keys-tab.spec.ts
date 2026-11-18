import { TestBed } from '@angular/core/testing';

import { TeamApiKey } from '../../../../shared/models/team.model';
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

    it('does not submit while the name is blank', async () => {
      const { component } = setup();
      component.cEnv.set('   ');

      await component.submitCreate();

      expect(createApiKey).not.toHaveBeenCalled();
    });
  });

  it('labels the environment type of a key, falling back to its name for older keys', () => {
    const { component } = setup();
    expect(component.environmentTypeLabel({ ...makeKey(5), environment_type: 'test' })).toBe('Test');
    expect(component.environmentTypeLabel({ ...makeKey(6), environment_type: undefined, environment: 'prod' })).toBe('Production');
    expect(component.environmentTypeLabel({ ...makeKey(7), environment_type: undefined, environment: 'staging-eu' })).toBe('Other');
  });
});
