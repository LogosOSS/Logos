import { TestBed } from '@angular/core/testing';
import { describe, expect, it, vi } from 'vitest';

import { AutoAllowedModel, TeamManagementService } from '../../../../core/services/team-management.service';
import { ModelsTabComponent } from './models-tab';

async function createFixture(
  options: { granted?: number[]; canEdit?: boolean; failGrant?: boolean; autoAllowed?: AutoAllowedModel[] } = {},
) {
  const service = {
    getTeamModelPermissions: vi.fn().mockResolvedValue([11]),
    getTeamProviderPermissions: vi.fn().mockResolvedValue([3]),
    getAllProviders: vi.fn().mockResolvedValue([{ id: 3, name: 'Example worker' }]),
    getProviderModels: vi.fn().mockResolvedValue([
      { model_id: 11, model_name: 'example-small' },
      { model_id: 12, model_name: 'example-large' },
    ]),
    getTeamAliasCatalog: vi.fn().mockResolvedValue([
      { alias_id: 1, alias: 'local-best', model_id: 12, model_name: 'example-large', in_scope: true },
      { alias_id: 2, alias: 'cloud-best', model_id: 21, model_name: 'example-cloud', in_scope: false },
    ]),
    getTeamAliasPermissions: vi.fn().mockResolvedValue(options.granted ?? []),
    getTeamAutoAllowedModels: vi.fn().mockResolvedValue(options.autoAllowed ?? []),
    setTeamAliasGrant: options.failGrant
      ? vi.fn().mockRejectedValue(new Error('denied'))
      : vi.fn().mockResolvedValue(undefined),
    setTeamModelPermissions: vi.fn().mockResolvedValue(undefined),
  };
  await TestBed.configureTestingModule({
    imports: [ModelsTabComponent],
    providers: [{ provide: TeamManagementService, useValue: service }],
  }).compileComponents();

  const fixture = TestBed.createComponent(ModelsTabComponent);
  fixture.componentRef.setInput('teamId', 7);
  fixture.componentRef.setInput('canEdit', options.canEdit ?? true);
  fixture.detectChanges();
  await vi.waitFor(() => expect(fixture.componentInstance.loading()).toBe(false));
  fixture.detectChanges();
  const root = fixture.nativeElement as HTMLElement;
  const switches = () => [...root.querySelectorAll<HTMLButtonElement>('button[role="switch"]')];
  return { fixture, root, switches, service };
}

describe('Team models tab alias grants', () => {
  it('lists every alias with its current target model', async () => {
    const { root, switches } = await createFixture();
    const rows = [...root.querySelectorAll('.alias-row')].map((row) => row.textContent ?? '');
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('local-best');
    expect(rows[0]).toContain('→ example-large');
    expect(rows[1]).toContain('Outside the team\'s privacy scope');
    expect(switches().map((s) => s.getAttribute('aria-checked'))).toEqual(['false', 'false']);
  });

  it('grants and revokes an alias with a single grant request each', async () => {
    const { fixture, switches, service } = await createFixture();
    switches()[0].click();
    await vi.waitFor(() => expect(fixture.componentInstance.aliasSaving().size).toBe(0));
    fixture.detectChanges();
    expect(service.setTeamAliasGrant).toHaveBeenNthCalledWith(1, 7, 1, true);
    expect(switches()[0].getAttribute('aria-checked')).toBe('true');

    switches()[0].click();
    await vi.waitFor(() => expect(fixture.componentInstance.aliasSaving().size).toBe(0));
    fixture.detectChanges();
    expect(service.setTeamAliasGrant).toHaveBeenNthCalledWith(2, 7, 1, false);
    expect(switches()[0].getAttribute('aria-checked')).toBe('false');
    expect(service.setTeamModelPermissions).not.toHaveBeenCalled();
  });

  it('blocks a new grant outside the privacy scope but keeps an existing one revocable', async () => {
    const blocked = await createFixture();
    expect(blocked.switches()[1].disabled).toBe(true);
    TestBed.resetTestingModule();

    const granted = await createFixture({ granted: [2] });
    expect(granted.switches()[1].disabled).toBe(false);
    granted.switches()[1].click();
    await vi.waitFor(() => expect(granted.service.setTeamAliasGrant).toHaveBeenCalledWith(7, 2, false));
  });

  it('keeps the confirmed state and shows an error when the grant fails', async () => {
    const { fixture, root, switches } = await createFixture({ failGrant: true });
    switches()[0].click();
    await vi.waitFor(() => expect(fixture.componentInstance.aliasError()).not.toBe(''));
    fixture.detectChanges();
    expect(switches()[0].getAttribute('aria-checked')).toBe('false');
    expect(root.textContent).toContain('Failed to update the alias local-best');
  });

  it('shows the alias grants read-only to a viewer who cannot edit', async () => {
    const { switches } = await createFixture({ canEdit: false, granted: [1] });
    expect(switches().every((s) => s.disabled)).toBe(true);
    expect(switches()[0].getAttribute('aria-checked')).toBe('true');
  });
});

describe('Team models tab auto-allowed models', () => {
  it('hides the section while no provider supplies automatic access', async () => {
    const { root } = await createFixture();
    expect(root.textContent).not.toContain('Auto-Allowed Models');
    expect(root.querySelector('.auto-allowed-table')).toBeNull();
  });

  it('lists synced models apart from individual grants with the provider that supplies them', async () => {
    const { root, service } = await createFixture({
      autoAllowed: [
        { model_id: 11, model_name: 'example-small', provider_id: 5, provider_name: 'Example cloud A' },
        { model_id: 31, model_name: 'example-synced', provider_id: 5, provider_name: 'Example cloud A' },
        { model_id: 31, model_name: 'example-synced', provider_id: 6, provider_name: 'Example cloud B' },
      ],
    });
    expect(service.getTeamAutoAllowedModels).toHaveBeenCalledWith(7);
    expect(root.textContent).toContain('These models have no individual grant.');
    const rows = [...root.querySelectorAll('.auto-allowed-table .table-row')].map((row) => row.textContent ?? '');
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('example-small');
    expect(rows[0]).toContain('Also granted individually');
    expect(rows[1]).toContain('example-synced');
    expect(rows[1]).toContain('Example cloud A');
    expect(rows[1]).toContain('Example cloud B');
    expect(rows[1]).not.toContain('Also granted individually');
    // No remove action: the grant belongs to the provider option, not to the model.
    expect(root.querySelector('.auto-allowed-table button')).toBeNull();
    // The Team Models table keeps listing only the individual grant.
    const tables = root.querySelectorAll('app-data-table');
    expect(tables[0].textContent).not.toContain('example-synced');
  });
});
