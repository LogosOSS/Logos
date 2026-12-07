import { inject, effect } from '@angular/core';
import { CanActivateFn, Router, UrlTree } from '@angular/router';
import { AuthService, AuthStatus } from '../services/auth.service';
import { HOME_ROUTE } from '../../../shared/constants/nav-items';
import { canDeploy } from '../models/user.model';

/**
 * The Deployments pages: for a user whom this Logos lets deploy (`can_deploy` on /api/me). A Logos admin always may;
 * app admins and app developers only on a Logos without protection, such as Dev or Test. The web service checks the
 * same rule on each call. Anyone else goes to the home page of their role.
 */
export const canDeployGuard: CanActivateFn = () => {
  const auth   = inject(AuthService);
  const router = inject(Router);

  const decide = (status: AuthStatus): boolean | UrlTree => {
    if (status !== 'authenticated') return router.parseUrl('/');
    const role = auth.role();
    if (!role) return router.parseUrl('/');
    if (canDeploy(auth.currentUser())) return true;
    return router.parseUrl(HOME_ROUTE[role]);
  };

  if (auth.status() !== 'checking') return decide(auth.status());

  return new Promise<boolean | UrlTree>(resolve => {
    const ref = effect(() => {
      const s = auth.status();
      if (s !== 'checking') {
        ref.destroy();
        resolve(decide(s));
      }
    });
  });
};
