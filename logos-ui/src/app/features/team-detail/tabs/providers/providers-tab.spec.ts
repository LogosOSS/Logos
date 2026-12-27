import { TestBed } from '@angular/core/testing';
import { describe, expect, it, vi } from 'vitest';

import { TeamManagementService } from '../../../../core/services/team-management.service';
import { ProvidersTabComponent } from './providers-tab';

async function createFixture(enabled: number[] = [], assigned = [4, 5]) {
  const service = {
    getTeamPermissionCatalog: vi.fn().mockResolvedValue([4, 5, 6, 7, 8, 9, 10, 11].map((id) => ({ id }))),
    getAllProviders: vi.fn().mockResolvedValue([
      { id: 4, name: 'Azure Example', provider_type: 'cloud', cloud_provider_type: 'azure' },
      { id: 5, name: 'OpenAI Example', provider_type: 'cloud', cloud_provider_type: 'openai' },
      { id: 6, name: 'Unassigned Azure', provider_type: 'cloud', cloud_provider_type: 'azure' },
      { id: 7, name: 'Campus worker', provider_type: 'logosnode', privacy_level: 'LOCAL' },
      { id: 8, name: 'Partner worker', provider_type: 'logosnode', privacy_level: 'THIRD_PARTY_HARDWARE' },
      { id: 9, name: 'Reserved worker', provider_type: 'logosnode', privacy_level: 'LOCAL', reserved: true },
      { id: 10, name: 'Anthropic Example', provider_type: 'cloud', cloud_provider_type: 'anthropic' },
      { id: 11, name: 'Generic Example', provider_type: 'cloud', cloud_provider_type: null },
    ]),
    getTeamProviderPermissions: vi.fn().mockResolvedValue(assigned),
    getTeamAllLocalProviders: vi.fn().mockResolvedValue({ enabled: false }),
    getTeamCloudAutoAccess: vi.fn().mockResolvedValue(enabled),
    setTeamAllLocalProviders: vi.fn().mockResolvedValue(undefined),
    setTeamCloudAutoAccess: vi.fn().mockResolvedValue(undefined),
    setTeamProviderPermissions: vi.fn().mockResolvedValue(undefined),
  };
  await TestBed.configureTestingModule({
    imports: [ProvidersTabComponent],
    providers: [{ provide: TeamManagementService, useValue: service }],
  }).compileComponents();

  const fixture = TestBed.createComponent(ProvidersTabComponent);
  fixture.componentRef.setInput('teamId', 7);
  fixture.componentRef.setInput('canEdit', true);
  fixture.componentRef.setInput('canManageLocal', true);
  fixture.detectChanges();
  await vi.waitFor(() => expect(fixture.componentInstance.loading()).toBe(false));
  fixture.detectChanges();
  const controls = () => [...(fixture.nativeElement as HTMLElement).querySelectorAll<HTMLInputElement>('input[aria-label^="Allow all synced models"]')];
  return { fixture, controls, service };
}

describe('Providers tab cloud model access', () => {
  it('shows independent controls only for assigned cloud providers', async () => {
    const { fixture, controls, service } = await createFixture([4], [4, 5, 7, 9, 10, 11]);
    expect(controls().map((input) => input.getAttribute('aria-label'))).toEqual([
      'Allow all synced models for Azure Example',
      'Allow all synced models for OpenAI Example',
      'Allow all synced models for Anthropic Example',
      'Allow all synced models for Generic Example',
    ]);
    expect(controls().map((input) => input.checked)).toEqual([true, false, false, false]);
    const control = controls()[2];
    control.click();
    await vi.waitFor(() => expect(fixture.componentInstance.updatingAutoAccess().size).toBe(0));
    fixture.detectChanges();
    expect(service.setTeamCloudAutoAccess).toHaveBeenNthCalledWith(1, 7, 10, true);
    expect(controls().map((input) => input.checked)).toEqual([true, false, true, false]);
    control.click();
    await vi.waitFor(() => expect(fixture.componentInstance.updatingAutoAccess().size).toBe(0));
    fixture.detectChanges();
    expect(service.setTeamCloudAutoAccess).toHaveBeenNthCalledWith(2, 7, 10, false);
    expect(control.checked).toBe(false);
  });

  it('retains the last confirmed preference and shows an error if saving fails', async () => {
    const { fixture, controls, service } = await createFixture([5]);
    const control = controls()[1];
    service.setTeamCloudAutoAccess.mockRejectedValueOnce(new Error('Save failed'));
    expect(control.checked).toBe(true);
    control.click();
    await vi.waitFor(() => expect(fixture.componentInstance.autoAccessError()).not.toBe(""));
    fixture.detectChanges();
    expect(control.checked).toBe(true);
    expect(fixture.nativeElement.textContent).toContain('Could not update automatic model access');
  });

  it('disables every cloud switch when the viewer cannot edit', async () => {
    const { fixture, controls, service } = await createFixture([4]);
    fixture.componentRef.setInput('canEdit', false);
    fixture.detectChanges();
    expect(controls().map((input) => input.disabled)).toEqual([true, true]);
    controls()[1].click();
    expect(service.setTeamCloudAutoAccess).not.toHaveBeenCalled();
  });
});

it('includes only local workers without modifying explicit provider selections', async () => {
  const { fixture, service } = await createFixture();
  const comp = fixture.componentInstance;
  const control = (fixture.nativeElement as HTMLElement).querySelector<HTMLInputElement>(
    'input[type="checkbox"]:not([aria-label])',
  )!;
  control.click();
  await vi.waitFor(() => expect(comp.allLocal()).toBe(true));
  expect(service.setTeamAllLocalProviders).toHaveBeenCalledExactlyOnceWith(7, true);
  expect(comp.assigned.map((p) => p.id)).toEqual([4, 5, 7]);
  expect([...comp.assignedIds()]).toEqual([4, 5]);
  expect(comp.available.map((p) => p.id)).toContain(9);
  comp.toggleStage(9);
  await comp.confirmAdd();
  expect(service.setTeamProviderPermissions).toHaveBeenCalledExactlyOnceWith(7, [4, 5, 9]);
  expect(comp.assigned.map((p) => p.id)).toEqual([4, 5, 7, 9]);
  expect(comp.inheritsLocal(comp.assigned.find((p) => p.id === 9)!)).toBe(false);
});
