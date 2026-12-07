import { Component, computed, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';

import { AuthService, AuthStatus } from '../services/auth.service';
import { User, UserRole } from '../models/user.model';
import { canDeployGuard } from './can-deploy.guard';

/**
 * The guard is the route-level boundary behind the shell's Deployments entry: it follows `can_deploy` from /api/me,
 * and without that flag only a Logos admin passes.
 */

@Component({ template: '' })
class Stub {}

const makeUser = (role: UserRole, canDeploy?: boolean): User => ({
  user_id: 1,
  username: 'operator',
  prename: 'Op',
  name: 'Erator',
  email: 'operator@example.com',
  role,
  teams: [],
  ...(canDeploy === undefined ? {} : { can_deploy: canDeploy }),
});

class FakeAuthService {
  currentUser = signal<User | null>(null);
  status = signal<AuthStatus>('authenticated');
  role = computed(() => this.currentUser()?.role ?? null);
}

describe('canDeployGuard', () => {
  let auth: FakeAuthService;
  let router: Router;

  beforeEach(async () => {
    auth = new FakeAuthService();
    await TestBed.configureTestingModule({
      providers: [
        provideRouter([
          { path: 'deployments', component: Stub, canActivate: [canDeployGuard] },
          { path: 'my-workspace', component: Stub },
          { path: 'user-management', component: Stub },
        ]),
        { provide: AuthService, useValue: auth },
      ],
    }).compileComponents();

    router = TestBed.inject(Router);
  });

  it.each(['app_developer', 'app_admin', 'logos_admin'] as const)(
    'lets an %s through when this Logos lets them deploy',
    async (role) => {
      auth.currentUser.set(makeUser(role, true));
      await router.navigate(['/deployments']);
      expect(router.url).toBe('/deployments');
    },
  );

  it.each([
    ['app_developer', '/my-workspace'],
    ['app_admin', '/user-management'],
  ] as const)('sends an %s to their home page when this Logos does not let them deploy', async (role, home) => {
    auth.currentUser.set(makeUser(role, false));
    await router.navigate(['/deployments']);
    expect(router.url).toBe(home);
  });

  it('lets only a Logos admin through when /api/me has no flag', async () => {
    auth.currentUser.set(makeUser('app_developer'));
    await router.navigate(['/deployments']);
    expect(router.url).toBe('/my-workspace');

    auth.currentUser.set(makeUser('logos_admin'));
    await router.navigate(['/deployments']);
    expect(router.url).toBe('/deployments');
  });

  it('waits for /api/me before it decides', async () => {
    auth.status.set('checking');
    const navigation = router.navigate(['/deployments']);
    auth.currentUser.set(makeUser('app_developer', true));
    auth.status.set('authenticated');
    TestBed.tick();
    await navigation;
    expect(router.url).toBe('/deployments');
  });
});
