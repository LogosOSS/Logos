import { SimpleChange } from '@angular/core';
import { ComponentFixture, TestBed } from '@angular/core/testing';

import { TeamManagementService } from '../../../core/services/team-management.service';
import { TeamApiKey, TeamDetail } from '../../../shared/models/team.model';
import { ApiKeyModalComponent } from './api-key-modal';

describe('ApiKeyModalComponent', () => {
  let fixture: ComponentFixture<ApiKeyModalComponent>;
  let component: ApiKeyModalComponent;
  let teamService: {
    updateApiKey: ReturnType<typeof vi.fn>;
    setCustomKeyPermissions: ReturnType<typeof vi.fn>;
    rotateApiKey: ReturnType<typeof vi.fn>;
    getApiKeyPermissionCatalog: ReturnType<typeof vi.fn>;
    getCustomKeyPermissions: ReturnType<typeof vi.fn>;
    getTeamProviderPermissions: ReturnType<typeof vi.fn>;
    getTeamModelPermissions: ReturnType<typeof vi.fn>;
    getApiKeyAliasCatalog: ReturnType<typeof vi.fn>;
    getApiKeyAliasPermissions: ReturnType<typeof vi.fn>;
    getTeamAliasPermissions: ReturnType<typeof vi.fn>;
    setApiKeyAliasGrant: ReturnType<typeof vi.fn>;
  };

  const key: TeamApiKey = {
    id: 42,
    name: 'developer-key',
    key_type: 'developer',
    monthly_budget_micro_cents: null,
    cloud_rpm_limit: null,
    cloud_tpm_limit: null,
    local_rpm_limit: null,
    local_tpm_limit: null,
  };

  beforeEach(async () => {
    teamService = {
      updateApiKey: vi.fn().mockResolvedValue(undefined),
      setCustomKeyPermissions: vi.fn().mockResolvedValue(undefined),
      rotateApiKey: vi.fn().mockResolvedValue({ result: 'ok', api_key: 'lg-rotated-123' }),
      getApiKeyPermissionCatalog: vi.fn().mockResolvedValue([
        { id: 10, name: 'team-provider', shared_local: true, models: [{ model_id: 20, model_name: 'team-model' }] },
        {
          id: 11,
          name: 'other-provider', cloud: true,
          models: [
            { model_id: 21, model_name: 'other-model' },
            { model_id: 20, model_name: 'team-model' },
          ],
        },
      ]),
      getCustomKeyPermissions: vi.fn().mockResolvedValue({
        provider_ids: [], model_ids: [], all_local_providers: false, all_synced_model_provider_ids: [],
      }),
      getTeamProviderPermissions: vi.fn().mockResolvedValue([10]),
      getTeamModelPermissions: vi.fn().mockResolvedValue([20]),
      getApiKeyAliasCatalog: vi.fn().mockResolvedValue([
        { alias_id: 1, alias: 'local-best', model_id: 21, model_name: 'other-model', in_scope: true },
        { alias_id: 2, alias: 'cloud-best', model_id: 22, model_name: 'cloud-model', in_scope: false },
        { alias_id: 3, alias: 'legacy-best', model_id: 20, model_name: 'team-model', in_scope: true },
      ]),
      getApiKeyAliasPermissions: vi.fn().mockResolvedValue([2, 3]),
      getTeamAliasPermissions: vi.fn().mockResolvedValue([1]),
      setApiKeyAliasGrant: vi.fn().mockResolvedValue(undefined),
    };

    await TestBed.configureTestingModule({
      imports: [ApiKeyModalComponent],
      providers: [{ provide: TeamManagementService, useValue: teamService }],
    }).compileComponents();

    fixture = TestBed.createComponent(ApiKeyModalComponent);
    component = fixture.componentInstance;
    component.visible = true;
    component.key = key;
    component.canEdit = true;
    fixture.detectChanges();
    // The dialog opens via a CDK Dialog signal effect and renders its content
    // into an overlay appended to document.body, not the fixture's own DOM
    // subtree; whenStable() flushes that effect before tests query the DOM.
    await fixture.whenStable();
  });

  it('distinguishes zero from an unlimited team default and preserves small overrides', async () => {
    component.team = { default_monthly_budget_micro_cents: 0 } as TeamDetail;
    expect(component.budgetLabel()).toBe('$0.00');
    component.team.default_monthly_budget_micro_cents = null;
    expect(component.budgetLabel()).toBe('Unlimited');
    component.key = { ...key, settings: { budget_limit_micro_cents: 1 } };
    component.ngOnChanges({ visible: new SimpleChange(false, true, false) });
    await fixture.whenStable();
    expect(component.budgetLabel()).toBe('$0.00000001');
    await component.save();
    expect(teamService.updateApiKey).toHaveBeenCalledWith(42, expect.objectContaining({ budget_limit_micro_cents: 1 }));
  });

  it('does not turn a malformed budget into an inherited limit', async () => {
    component.fBudget.set('abc');
    await component.save();
    expect(teamService.updateApiKey).not.toHaveBeenCalled();
    expect(component.saveError()).toContain('dollar amount');
  });

  it('allows an editor to enable custom permissions', () => {
    const toggle: HTMLButtonElement | null = document.querySelector('.toggle-btn');
    if (!toggle) throw new Error('toggle button not found');

    expect(toggle.disabled).toBe(false);
    toggle.click();

    expect(component.fCustom()).toBe(true);
  });

  it('offers every catalog provider and its models, not only the team permissions', async () => {
    component.teamId = 7;
    component.ngOnChanges({ visible: new SimpleChange(false, true, false) });
    await fixture.whenStable();

    expect(teamService.getApiKeyPermissionCatalog).toHaveBeenCalledWith(42);
    expect(component.allProviders().map((p) => p.id)).toEqual([10, 11]);
    expect(component.allModels().map((m) => m.id).sort()).toEqual([20, 21]);

    component.fCustom.set(true);
    component.selectedProviderIds.set(new Set([11]));

    expect(component.filteredModels().map((m) => m.id).sort()).toEqual([20, 21]);
  });

  it('updates provider and model permissions when saving an override', async () => {
    component.fCustom.set(true);
    component.selectedProviderIds.set(new Set([10]));
    component.selectedModelIds.set(new Set([20]));

    await component.save();

    expect(teamService.setCustomKeyPermissions).toHaveBeenCalledWith(42, {
      provider_ids: [10], model_ids: [20], all_local_providers: false, all_synced_model_provider_ids: [],
    });
  });

  it.each(['application', 'developer'] as const)('loads and saves automatic grants for a %s key', async (type) => {
    component.key = { ...key, key_type: type, use_custom_permissions: true };
    const custom = {
      provider_ids: [11], model_ids: [20], all_local_providers: true, all_synced_model_provider_ids: [11],
    };
    teamService.getCustomKeyPermissions.mockResolvedValue(custom);
    component.ngOnChanges({ visible: new SimpleChange(false, true, false) });
    await fixture.whenStable();
    fixture.detectChanges();
    const local = document.querySelector<HTMLInputElement>('.perm-local input')!;
    const synced = document.querySelector<HTMLInputElement>('.perm-synced input')!;
    expect(local.checked).toBe(true);
    expect(synced.checked).toBe(true);
    expect(component.isProviderSelected(10)).toBe(true);
    expect(component.selectedProviderIds().has(10)).toBe(false);
    await component.save();
    expect(teamService.setCustomKeyPermissions).toHaveBeenCalledWith(42, custom);
    local.click();
    synced.click();
    expect(component.isProviderSelected(10)).toBe(false);
    expect(component.syncedProviders().size).toBe(0);
    expect(component.isModelSelected(20)).toBe(true);
    component.toggleSyncedModels(11);
    component.toggleProvider(11);
    component.toggleProvider(11);
    expect(component.syncedProviders().size).toBe(0);
  });

  it('refuses to overwrite a key when its permissions did not load', async () => {
    teamService.getCustomKeyPermissions.mockRejectedValue(new Error('offline'));
    component.ngOnChanges({ visible: new SimpleChange(false, true, false) });
    await fixture.whenStable();
    component.fCustom.set(true);
    await component.save();
    expect(component.permsFailed()).toBe(true);
    expect(teamService.setCustomKeyPermissions).not.toHaveBeenCalled();
    expect(teamService.updateApiKey).not.toHaveBeenCalled();
  });

  describe('alias grants', () => {
    async function reopen(): Promise<void> {
      component.teamId = 7;
      component.ngOnChanges({ visible: new SimpleChange(false, true, false) });
      await fixture.whenStable();
    }

    it('loads the alias catalog with each alias target and the stored key grants', async () => {
      await reopen();

      expect(teamService.getApiKeyAliasCatalog).toHaveBeenCalledWith(42);
      expect(teamService.getTeamAliasPermissions).toHaveBeenCalledWith(7);
      expect(component.allAliases().map((a) => a.alias)).toEqual(['local-best', 'cloud-best', 'legacy-best']);
      expect([...component.selectedAliasIds()].sort()).toEqual([2, 3]);
      expect(component.teamAliasIds().size).toBe(1);
    });

    it('refuses a new grant outside the privacy scope but allows revoking an existing one', async () => {
      await reopen();
      const [inScope, outOfScope] = component.allAliases();

      expect(component.canToggleAlias(inScope)).toBe(true);
      expect(component.canToggleAlias(outOfScope)).toBe(true);
      component.toggleAlias(outOfScope);
      expect(component.isAliasSelected(2)).toBe(false);
      expect(component.canToggleAlias(outOfScope)).toBe(false);
      component.toggleAlias(outOfScope);
      expect(component.isAliasSelected(2)).toBe(false);
    });

    it('saves only the changed alias grants after the key update', async () => {
      await reopen();
      const order: string[] = [];
      teamService.updateApiKey.mockImplementation(async () => {
        order.push('update');
      });
      teamService.setApiKeyAliasGrant.mockImplementation(async () => {
        order.push('alias');
      });
      component.fCustom.set(true);
      component.toggleAlias(component.allAliases()[0]);
      component.toggleAlias(component.allAliases()[2]);

      await component.save();

      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledTimes(2);
      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledWith(42, 1, true);
      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledWith(42, 3, false);
      expect(order[0]).toBe('update');
    });

    it('compares a retry with the stored grants after a partly failed save', async () => {
      await reopen();
      component.fCustom.set(true);
      teamService.setApiKeyAliasGrant.mockImplementation(async (_key: number, id: number) => {
        if (id === 3) throw new Error('rejected');
      });
      teamService.getApiKeyAliasPermissions.mockResolvedValue([1, 2, 3]);
      component.toggleAlias(component.allAliases()[0]);
      component.toggleAlias(component.allAliases()[2]);

      await component.save();
      expect(component.saveError()).toBe('Failed to save, please try again.');

      // The grant of alias 1 succeeded. Clearing it again must revoke it.
      teamService.setApiKeyAliasGrant.mockClear();
      teamService.setApiKeyAliasGrant.mockResolvedValue(undefined);
      component.toggleAlias(component.allAliases()[0]);
      await component.save();

      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledTimes(2);
      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledWith(42, 1, false);
      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledWith(42, 3, false);
    });

    it('reads the stored grants before a retry when the reload after a failure fails too', async () => {
      await reopen();
      component.fCustom.set(true);
      teamService.setApiKeyAliasGrant.mockRejectedValueOnce(new Error('rejected'));
      teamService.getApiKeyAliasPermissions.mockRejectedValueOnce(new Error('offline'));
      component.toggleAlias(component.allAliases()[0]);

      await component.save();
      expect(component.saveError()).toBe('Failed to save, please try again.');

      // The stored grants now include alias 1, so a cleared selection revokes it.
      teamService.getApiKeyAliasPermissions.mockResolvedValue([1, 2, 3]);
      teamService.setApiKeyAliasGrant.mockClear();
      teamService.setApiKeyAliasGrant.mockResolvedValue(undefined);
      component.toggleAlias(component.allAliases()[0]);
      await component.save();

      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledTimes(1);
      expect(teamService.setApiKeyAliasGrant).toHaveBeenCalledWith(42, 1, false);
    });

    it('does not write alias grants for a key that inherits team permissions', async () => {
      await reopen();
      component.fCustom.set(false);

      await component.save();

      expect(teamService.setApiKeyAliasGrant).not.toHaveBeenCalled();
    });
  });

  describe('developer SLO inheritance reset', () => {
    it('offers a reset action that saves default_priority 0 for developer keys', async () => {
      const developerKey: TeamApiKey = {
        ...key,
        default_priority: 1,
      };
      component.key = developerKey;
      component.team = { id: 1, name: 't', priority: 10 } as never;
      component.ngOnChanges({
        visible: new SimpleChange(false, true, false),
        key: new SimpleChange(null, developerKey, false),
      });
      await fixture.whenStable();

      expect(component.fSlo()).toBe('ux-background');
      // Placeholder must reflect team inheritance (10 → critical), not the
      // key's current explicit background tier.
      expect(component.inheritedEffectiveSlo()).toBe('ux-critical');
      expect(component.canResetDeveloperSlo()).toBe(true);

      component.resetDeveloperSloToInherited();
      expect(component.fSlo()).toBe('');
      expect(component.canResetDeveloperSlo()).toBe(false);

      await component.save();

      expect(teamService.updateApiKey).toHaveBeenCalledWith(
        42,
        expect.objectContaining({ default_priority: 0 }),
      );
    });

    it('does not offer the reset action for application keys', async () => {
      const appKey: TeamApiKey = {
        ...key,
        key_type: 'application',
        default_priority: 5,
      };
      component.key = appKey;
      component.ngOnChanges({
        visible: new SimpleChange(false, true, false),
        key: new SimpleChange(null, appKey, false),
      });
      await fixture.whenStable();

      expect(component.fSlo()).toBe('ux-high-prio');
      expect(component.canResetDeveloperSlo()).toBe(false);
    });
  });

  describe('rotation', () => {
    it('updates the shared key object after a successful rotation', async () => {
      key.key_value = 'lg-old-key-42';

      await component.confirmRotate();

      expect(teamService.rotateApiKey).toHaveBeenCalledWith(42);
      expect(key.key_value).toBe('lg-rotated-123');
      expect(component.effectiveKeyValue()).toBe('lg-rotated-123');
      expect(component.rotateConfirm()).toBe(false);
      expect(component.rotateError()).toBe('');
    });

    it('lets a manager rotate a personal key whose value is withheld', async () => {
      key.key_value = undefined;
      teamService.rotateApiKey.mockResolvedValueOnce({ result: 'API key rotated successfully' });
      component.ngOnChanges({ key: new SimpleChange(null, key, false) });
      fixture.changeDetectorRef.markForCheck();
      await fixture.whenStable();

      // The dialog renders into an overlay on document.body.
      expect(document.querySelector('.btn-rotate')).not.toBeNull();
      expect(document.querySelector('.btn-copy')).toBeNull();

      await component.confirmRotate();

      expect(teamService.rotateApiKey).toHaveBeenCalledWith(42);
      expect(key.key_value).toBeUndefined();
      expect(component.rotateConfirm()).toBe(false);
    });

    it('shows the rotated key when the modal is closed and reopened', async () => {
      key.key_value = 'lg-old-key-42';

      await component.confirmRotate();

      // Reopening the modal re-runs initForm via ngOnChanges, resetting the
      // transient form state; the displayed value must come from the (now
      // rotated) key object, not a stale pre-rotation value.
      component.ngOnChanges({
        visible: new SimpleChange(false, true, false),
        key: new SimpleChange(null, key, false),
      });

      expect(component.effectiveKeyValue()).toBe('lg-rotated-123');
      expect(component.maskedKey()).toContain('lg-rotated-123');
    });

    it('keeps the old key and reports an error when rotation fails', async () => {
      teamService.rotateApiKey.mockRejectedValue(new Error('boom'));
      key.key_value = 'lg-old-key-42';
      component.requestRotate();

      await component.confirmRotate();

      expect(key.key_value).toBe('lg-old-key-42');
      expect(component.effectiveKeyValue()).toBe('lg-old-key-42');
      expect(component.rotateError()).toBe('Failed to rotate key, please try again.');
      // The confirm box stays open so the user can retry or cancel.
      expect(component.rotateConfirm()).toBe(true);
    });
  });
});
