import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap, Router } from '@angular/router';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { AuthService } from '../../core/auth/services/auth.service';
import { User } from '../../core/auth/models/user.model';
import { TeamManagementService } from '../../core/services/team-management.service';
import { TeamDetail as TeamDetailModel, TeamMember } from '../../shared/models/team.model';
import { TeamDetail } from './team-detail';

describe('TeamDetail', () => {
  let component: TeamDetail;
  let getTeamWithMembers: ReturnType<typeof vi.fn>;
  let currentUserSignal: ReturnType<typeof signal<User | null>>;
  let queryParamMap: ReturnType<typeof convertToParamMap>;

  beforeEach(async () => {
    getTeamWithMembers = vi.fn().mockRejectedValue(new Error('offline'));
    currentUserSignal = signal(null);
    queryParamMap = convertToParamMap({});
    await TestBed.configureTestingModule({
      imports: [TeamDetail],
      providers: [
        // A getter so a test can change the query params before ngOnInit runs.
        { provide: ActivatedRoute, useValue: {
          get snapshot() { return { paramMap: convertToParamMap({ id: '5' }), queryParamMap }; },
        } },
        { provide: Router, useValue: {} },
        { provide: AuthService, useValue: { currentUser: currentUserSignal } },
        { provide: TeamManagementService, useValue: { getTeamWithMembers } },
      ],
    })
      .overrideComponent(TeamDetail, { set: { template: '' } })
      .compileComponents();
    component = TestBed.createComponent(TeamDetail).componentInstance;
  });

  it('loads the team named in the route on start', async () => {
    component.ngOnInit();
    await vi.waitFor(() => expect(getTeamWithMembers).toHaveBeenCalledWith(5));
  });

  it('opens the tab named by the tab query parameter', () => {
    queryParamMap = convertToParamMap({ tab: 'models' });
    component.ngOnInit();
    expect(component.activeTab()).toBe('models');
  });

  it('ignores an unknown tab query parameter and stays on the overview', () => {
    queryParamMap = convertToParamMap({ tab: 'not-a-tab' });
    component.ngOnInit();
    expect(component.activeTab()).toBe('overview');
  });

  it('keeps saved public stats choices in the team model for later tab visits', () => {
    component.team.set({
      id: 5, name: 'Research team', show_on_public_stats: false, public_category: null,
    } as TeamDetailModel);
    component.applyPublicStats({ show_on_public_stats: true, public_category: 'Research' });
    expect(component.team()).toMatchObject({
      id: 5, name: 'Research team', show_on_public_stats: true, public_category: 'Research',
    });
    expect(getTeamWithMembers).not.toHaveBeenCalled();
  });

  it('reloads the same team on refresh', async () => {
    component.ngOnInit();
    component.refresh();
    await vi.waitFor(() => expect(getTeamWithMembers).toHaveBeenCalledTimes(2));
    expect(getTeamWithMembers).toHaveBeenLastCalledWith(5);
  });

  const member = (username: string, is_owner: boolean): TeamMember =>
    ({ username, is_owner } as TeamMember);
  const signedIn = (username: string, role: User['role']): User =>
    ({ username, role } as User);

  it('shows the model-request section to an owner of either supported role', () => {
    component.members.set([member('alexandra.szuminska', true)]);
    currentUserSignal.set(signedIn('alexandra.szuminska', 'app_admin'));
    expect(component.isTeamOwner()).toBe(true);
    // A Logos admin who really owns the team keeps access too.
    currentUserSignal.set(signedIn('alexandra.szuminska', 'logos_admin'));
    expect(component.isTeamOwner()).toBe(true);
  });

  it('hides the section from administrators who are not owners of the team', () => {
    component.members.set([member('alexandra.szuminska', true)]);
    currentUserSignal.set(signedIn('tobias.wasner', 'logos_admin'));
    expect(component.isTeamOwner()).toBe(false);
  });
});
