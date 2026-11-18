import { SimpleChange } from '@angular/core';
import { ComponentFixture, TestBed } from '@angular/core/testing';

import { TeamManagementService } from '../../../core/services/team-management.service';
import { TeamApiKey } from '../../../shared/models/team.model';
import { ApiKeyModalComponent } from './api-key-modal';

describe('ApiKeyModalComponent', () => {
  let fixture: ComponentFixture<ApiKeyModalComponent>;
  let component: ApiKeyModalComponent;
  let teamService: {
    updateApiKey: ReturnType<typeof vi.fn>;
    setApiKeyProviderPermissions: ReturnType<typeof vi.fn>;
    setApiKeyModelPermissions: ReturnType<typeof vi.fn>;
    rotateApiKey: ReturnType<typeof vi.fn>;
    getApiKeyPermissionCatalog: ReturnType<typeof vi.fn>;
    getApiKeyProviderPermissions: ReturnType<typeof vi.fn>;
    getApiKeyModelPermissions: ReturnType<typeof vi.fn>;
    getTeamProviderPermissions: ReturnType<typeof vi.fn>;
    getTeamModelPermissions: ReturnType<typeof vi.fn>;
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
      setApiKeyProviderPermissions: vi.fn().mockResolvedValue(undefined),
      setApiKeyModelPermissions: vi.fn().mockResolvedValue(undefined),
      rotateApiKey: vi.fn().mockResolvedValue({ result: 'ok', api_key: 'lg-rotated-123' }),
      getApiKeyPermissionCatalog: vi.fn().mockResolvedValue([
        { id: 10, name: 'team-provider', models: [{ model_id: 20, model_name: 'team-model' }] },
        {
          id: 11,
          name: 'other-provider',
          models: [
            { model_id: 21, model_name: 'other-model' },
            { model_id: 20, model_name: 'team-model' },
          ],
        },
      ]),
      getApiKeyProviderPermissions: vi.fn().mockResolvedValue([]),
      getApiKeyModelPermissions: vi.fn().mockResolvedValue([]),
      getTeamProviderPermissions: vi.fn().mockResolvedValue([10]),
      getTeamModelPermissions: vi.fn().mockResolvedValue([20]),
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

    expect(teamService.setApiKeyProviderPermissions).toHaveBeenCalledWith(42, [10]);
    expect(teamService.setApiKeyModelPermissions).toHaveBeenCalledWith(42, [20]);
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

  describe('environment name and type', () => {
    const appKey: TeamApiKey = {
      ...key,
      id: 43,
      key_type: 'application',
      environment: 'staging-eu',
      environment_type: 'test',
    };

    const open = async (target: TeamApiKey) => {
      component.key = target;
      component.ngOnChanges({
        visible: new SimpleChange(false, true, false),
        key: new SimpleChange(null, target, false),
      });
      await fixture.whenStable();
    };

    it('preselects the stored name and type and saves both', async () => {
      await open(appKey);
      expect(component.fEnv()).toBe('staging-eu');
      expect(component.fEnvType()).toBe('test');

      component.fEnv.set(' staging-us ');
      component.fEnvType.set('production');
      await component.save();

      expect(teamService.updateApiKey).toHaveBeenCalledWith(
        43,
        expect.objectContaining({ environment: 'staging-us', environment_type: 'production' }),
      );
    });

    it('derives the type of an older key without one from its name', async () => {
      await open({ ...appKey, environment: 'prod', environment_type: null });
      expect(component.fEnvType()).toBe('production');
      await open({ ...appKey, environment: 'staging', environment_type: undefined });
      expect(component.fEnvType()).toBe('other');
    });

    it('does not save an application key with a blank name', async () => {
      await open(appKey);
      component.fEnv.set('  ');

      await component.save();

      expect(teamService.updateApiKey).not.toHaveBeenCalled();
    });
  });
});
