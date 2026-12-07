import { TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap } from '@angular/router';
import { describe, expect, it, vi } from 'vitest';

import { ModelManagementService } from '../../core/services/model-management.service';
import { TeamManagementService } from '../../core/services/team-management.service';
import { KeyAccess, ModelAccessResponse, ProviderGrant, TeamAccess } from '../../shared/models/model-access.model';
import { ModelAccess } from './model-access';

describe('ModelAccess', () => {
  it('loads the access of the model named in the route on start', async () => {
    const getModelAccess = vi.fn().mockResolvedValue(null);
    await TestBed.configureTestingModule({
      imports: [ModelAccess],
      providers: [
        { provide: ActivatedRoute, useValue: { snapshot: { paramMap: convertToParamMap({ id: '12' }) } } },
        { provide: ModelManagementService, useValue: { getModelAccess } },
        { provide: TeamManagementService, useValue: {} },
      ],
    })
      .overrideComponent(ModelAccess, { set: { template: '' } })
      .compileComponents();

    TestBed.createComponent(ModelAccess).componentInstance.ngOnInit();
    await vi.waitFor(() => expect(getModelAccess).toHaveBeenCalledWith(12));
  });
});

describe('Editing model access', () => {
  it('explains a blocked worker and keeps save errors on the key row', async () => {
    const { provideRouter } = await import('@angular/router');
    const update = vi.fn().mockRejectedValue(new Error('Not saved'));
    const grant = (provider_id: number, eligible: boolean, inherited_local = false) => ({
      provider_id, eligible, inherited_local, granted: inherited_local,
    });
    await TestBed.configureTestingModule({
      imports: [ModelAccess],
      providers: [
        provideRouter([]),
        { provide: ActivatedRoute, useValue: { snapshot: { paramMap: convertToParamMap({ id: '12' }) } } },
        { provide: ModelManagementService, useValue: { getModelAccess: () => Promise.resolve({
          model: { id: 12 },
          providers: [
            { provider_id: 1, name: 'Local worker', privacy_level: 'LOCAL', request_count: 0 },
            { provider_id: 2, name: 'External worker', privacy_level: 'THIRD_PARTY_HARDWARE', request_count: 0 },
          ],
          teams: [{ team_id: 1, team_name: 'Local team', privacy_scope: 'LOCAL',
            all_local_providers: true, model_grant: false, effective_access: false,
            automatic_provider_ids: [], provider_grants: [grant(1, true, true), grant(2, false)] }],
          api_keys: [{ key_id: 4, key_name: 'Example Key', team_id: 1, team_name: 'Local team',
            privacy_scope: 'LOCAL', is_active: true, model_grant: false, effective_access: false,
            provider_grants: [grant(1, true), grant(2, false)] }],
        }) } },
        { provide: TeamManagementService, useValue: { setSingleKeyGrant: update } },
      ],
    }).compileComponents();
    const fixture = TestBed.createComponent(ModelAccess);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    const page = fixture.nativeElement as HTMLElement;
    const team = page.querySelectorAll('section')[1];
    expect(team.querySelector('[data-label="External worker"] input')).toBeNull();
    expect(team.querySelector('[data-label="External worker"]')?.textContent).toContain('Third-party hardware');
    expect((team.querySelector('[data-label="Local worker"] input') as HTMLInputElement).disabled).toBe(true);

    const keyTable = page.querySelectorAll('section')[2];
    const checkbox = keyTable.querySelector('[data-label="Local worker"] input') as HTMLInputElement;
    checkbox.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(update).toHaveBeenCalledExactlyOnceWith(4, 'provider', 1, true);
    expect(checkbox.checked).toBe(false);
    expect(keyTable.querySelector('[role="alert"]')?.textContent).toContain('Could not confirm');
    expect(team.querySelector('[role="alert"]')).toBeNull();
  });

  it('names the alias that gives a team and a key the model', async () => {
    const { provideRouter } = await import('@angular/router');
    const granted = { provider_id: 1, eligible: true, inherited_local: false, granted: true };
    await TestBed.configureTestingModule({
      imports: [ModelAccess],
      providers: [
        provideRouter([]),
        { provide: ActivatedRoute, useValue: { snapshot: { paramMap: convertToParamMap({ id: '12' }) } } },
        { provide: ModelManagementService, useValue: { getModelAccess: () => Promise.resolve({
          model: { id: 12 },
          providers: [{ provider_id: 1, name: 'Local worker', privacy_level: 'LOCAL', request_count: 0 }],
          teams: [{ team_id: 1, team_name: 'Alias team', privacy_scope: 'LOCAL', all_local_providers: false,
            model_grant: false, alias_grants: ['local-best'], effective_access: true,
            automatic_provider_ids: [], provider_grants: [granted] }],
          api_keys: [{ key_id: 4, key_name: 'Example Key', team_id: 1, team_name: 'Alias team',
            privacy_scope: 'LOCAL', is_active: true, model_grant: false, alias_grants: ['local-best'],
            effective_access: true, provider_grants: [granted] }],
        }) } },
        { provide: TeamManagementService, useValue: {} },
      ],
    }).compileComponents();
    const fixture = TestBed.createComponent(ModelAccess);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    const page = fixture.nativeElement as HTMLElement;
    const notes = [...page.querySelectorAll('.grant-note--alias')].map((n) => n.textContent?.trim());
    expect(notes).toEqual(['via alias local-best', 'via alias local-best']);
    expect(page.querySelector('.status-badge--provider-only')).toBeNull();
  });
});

describe('Model access matrix mutations', () => {
  const eligible: ProviderGrant = { provider_id: 7, eligible: true, granted: false, inherited_local: false };
  const team: TeamAccess = {
    team_id: 3, team_name: 'Example', privacy_scope: 'LOCAL', all_local_providers: false, model_grant: false,
    provider_grants: [eligible], automatic_provider_ids: [], effective_access: false,
  };
  const key: KeyAccess = {
    key_id: 4, key_name: 'Custom', team_id: 3, team_name: 'Example', privacy_scope: 'LOCAL', is_active: true,
    model_grant: true, provider_grants: [eligible], effective_access: false,
  };
  const response: ModelAccessResponse = {
    model: { id: 12, name: 'Model', description: null, tags: null, aliases: [], input_usd_per_million: null,
      output_usd_per_million: null, max_input_tokens: null, last_used_at: null },
    providers: [], teams: [team], api_keys: [key],
  };

  function setup() {
    const getModelAccess = vi.fn().mockResolvedValue(response);
    const service = {
      addTeamProviderPermission: vi.fn().mockResolvedValue(undefined),
      removeTeamProviderPermission: vi.fn().mockResolvedValue(undefined),
      setTeamAllLocalProviders: vi.fn().mockResolvedValue(undefined),
      setTeamModelGrant: vi.fn().mockResolvedValue(undefined),
      setSingleKeyGrant: vi.fn().mockResolvedValue(undefined),
    };
    TestBed.configureTestingModule({
      providers: [
        { provide: ActivatedRoute, useValue: { snapshot: { paramMap: convertToParamMap({ id: '12' }) } } },
        { provide: ModelManagementService, useValue: { getModelAccess } },
        { provide: TeamManagementService, useValue: service },
      ],
    });
    const component = TestBed.runInInjectionContext(() => new ModelAccess());
    component.access.set(response);
    const event = { target: document.createElement('input') } as unknown as Event;
    return { component, service, getModelAccess, event };
  }

  it('adds and removes a single eligible provider without touching inherited or blocked grants', async () => {
    const { component, service, getModelAccess, event } = setup();
    component.toggleProviderGrant(team, { ...eligible, eligible: false }, event);
    component.toggleProviderGrant(team, { ...eligible, granted: true, inherited_local: true }, event);
    expect(getModelAccess).not.toHaveBeenCalled();
    component.toggleProviderGrant(team, eligible, event);
    await vi.waitFor(() => expect(component.toggling()).toBe(false));
    component.toggleProviderGrant(team, { ...eligible, granted: true }, event);
    await vi.waitFor(() => expect(component.toggling()).toBe(false));
    expect(service.addTeamProviderPermission).toHaveBeenCalledExactlyOnceWith(3, 7);
    expect(service.removeTeamProviderPermission).toHaveBeenCalledExactlyOnceWith(3, 7);
    expect(getModelAccess.mock.calls).toEqual([[12], [12]]);
  });

  it('keeps the local provider switch, team model grant and custom key model grant separate', async () => {
    const { component, service, event } = setup();
    component.toggleAllLocal(team, event);
    component.toggleModel(team, event);
    expect(service.setTeamModelGrant).not.toHaveBeenCalled();
    await vi.waitFor(() => expect(component.toggling()).toBe(false));
    component.toggleModel(team, event);
    await vi.waitFor(() => expect(component.toggling()).toBe(false));
    component.toggleModel(key, event);
    await vi.waitFor(() => expect(component.toggling()).toBe(false));
    expect(service.setTeamAllLocalProviders).toHaveBeenCalledExactlyOnceWith(3, true);
    expect(service.setTeamModelGrant).toHaveBeenCalledExactlyOnceWith(3, 12, true);
    expect(service.setSingleKeyGrant).toHaveBeenCalledExactlyOnceWith(4, 'model', 12, false);
  });

  it('does not change an inactive key or grant a model with no eligible provider', () => {
    const { component, service, event } = setup();
    const inactive = { ...key, is_active: false };
    component.toggleModel(inactive, event);
    component.toggleKeyProvider(inactive, eligible, event);
    component.toggleKeyProvider(key, { ...eligible, eligible: false }, event);
    component.toggleKeyProvider(key, { ...eligible, reserved_blocked: true }, event);
    component.toggleModel({ ...team, provider_grants: [] }, event);
    component.access.set(null);
    component.toggleModel(team, event);
    expect(service.setSingleKeyGrant).not.toHaveBeenCalled();
    expect(service.setTeamModelGrant).not.toHaveBeenCalled();
  });

  it('treats an alias grant like a model grant for the row status', () => {
    const { component } = setup();
    const aliasOnly: TeamAccess = { ...team, alias_grants: ['local-best'],
      provider_grants: [{ ...eligible, granted: true }], effective_access: true };
    expect(component.hasModelAccessGrant(aliasOnly)).toBe(true);
    expect(component.isProviderOnly({ ...aliasOnly, effective_access: false })).toBe(false);
    expect(component.isOrphaned({ ...aliasOnly, provider_grants: [eligible] })).toBe(true);
    expect(component.aliasGrantsOf(team)).toEqual([]);
  });

  it('finds custom keys by owning team or key name', () => {
    const { component } = setup();
    const standalone = { ...key, key_id: 5, key_name: 'Standalone', team_name: null };
    component.access.set({ ...response, api_keys: [key, standalone] });
    component.keySearch.set(' EXAMPLE ');
    expect(component.visibleKeys()).toEqual([key]);
    component.keySearch.set('standalone');
    expect(component.visibleKeys()).toEqual([standalone]);
  });
});
