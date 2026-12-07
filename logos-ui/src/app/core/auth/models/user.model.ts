export type UserRole = 'logos_admin' | 'app_admin' | 'app_developer';

export interface Team {
  id: number;
  name: string;
}

export interface User {
  user_id: number;
  username: string;
  prename: string;
  name: string;
  email: string;
  role: UserRole;
  teams: Team[];
  /**
   * Whether this Logos lets the user use the Deployments page. A Logos admin always may. App admins and app
   * developers may only on a Logos without protection, such as Dev or Test. The web service checks the same rule.
   */
  can_deploy?: boolean;
}

/** Whether the user may open the Deployments page. Without the flag, only a Logos admin may. */
export function canDeploy(user: User | null): boolean {
  return !!user && (user.can_deploy ?? user.role === 'logos_admin');
}
