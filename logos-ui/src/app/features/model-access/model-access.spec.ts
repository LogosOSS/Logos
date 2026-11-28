import { TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap } from '@angular/router';
import { describe, expect, it, vi } from 'vitest';

import { ModelManagementService } from '../../core/services/model-management.service';
import { TeamManagementService } from '../../core/services/team-management.service';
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
});
