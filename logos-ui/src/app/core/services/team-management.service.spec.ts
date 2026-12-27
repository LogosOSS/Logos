import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';

import { TeamManagementService } from './team-management.service';

describe('TeamManagementService grant endpoints', () => {
  let service: TeamManagementService;
  let http: HttpTestingController;

  beforeEach(() => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting()] });
    service = TestBed.inject(TeamManagementService);
    http = TestBed.inject(HttpTestingController);
  });

  afterEach(() => http.verify());

  it('submits the email only when adding the person and keeps the existing ID format', async () => {
    const path = '/api/teams/3/members';
    const owner = service.addTeamMember(3, ' owner@example.org ', 'owner');
    const request = http.expectOne({ method: 'POST', url: path });
    expect(request.request.body).toEqual({ email: 'owner@example.org', is_owner: true });
    request.flush(null);
    await owner;

    const member = service.addTeamMember(3, 5, 'member');
    const selected = http.expectOne({ method: 'POST', url: path });
    expect(selected.request.body).toEqual({ user_id: 5 });
    selected.flush(null);
    await member;
  });

  it('updates only the chosen team model', async () => {
    const pending = service.setTeamModelGrant(3, 12, false);
    const request = http.expectOne({ method: 'PUT', url: '/api/admin/teams/3/model-permissions/12' });
    expect(request.request.body).toEqual({ enabled: false });
    request.flush(null);
    await pending;
  });

  it('reads cloud opt-ins and saves one provider at a time', async () => {
    const path = '/api/admin/teams/3/cloud-model-auto-access';
    const current = service.getTeamCloudAutoAccess(3);
    http.expectOne({ method: 'GET', url: path }).flush([7]);
    expect(await current).toEqual([7]);

    const pending = service.setTeamCloudAutoAccess(3, 8, true);
    const request = http.expectOne({ method: 'PUT', url: path + '/8' });
    expect(request.request.body).toEqual({ enabled: true });
    request.flush(null);
    await pending;
  });

  it('reads and updates the independent all-local-provider switch', async () => {
    const current = service.getTeamAllLocalProviders(3);
    http.expectOne({ method: 'GET', url: '/api/admin/teams/3/all-local-providers' }).flush({ enabled: false });
    expect(await current).toEqual({ enabled: false });

    const pending = service.setTeamAllLocalProviders(3, true);
    const request = http.expectOne({ method: 'PUT', url: '/api/admin/teams/3/all-local-providers' });
    expect(request.request.body).toEqual({ enabled: true });
    request.flush(null);
    await pending;
  });

  it.each(['model', 'provider'] as const)('updates only the chosen custom key %s grant', async (kind) => {
    const pending = service.setSingleKeyGrant(4, kind, 7, true);
    const request = http.expectOne({ method: 'PUT', url: '/api/admin/api-keys/4/' + kind + '-permissions/7' });
    expect(request.request.body).toEqual({ enabled: true });
    request.flush(null);
    await pending;
  });

  it('requests the effective provider set only when explicitly selected', async () => {
    const explicit = service.getTeamProviderPermissions(3);
    http.expectOne('/api/admin/teams/3/provider-permissions').flush([7]);
    expect(await explicit).toEqual([7]);

    const effective = service.getTeamProviderPermissions(3, true);
    http.expectOne('/api/admin/teams/3/provider-permissions?effective=true').flush([7, 8]);
    expect(await effective).toEqual([7, 8]);
  });
});
