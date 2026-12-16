import { Routes } from '@angular/router';
import { authGuard } from './core/auth/guards/auth.guard';
import { roleGuard } from './core/auth/guards/role.guard';
import { hasKeysGuard } from './core/auth/guards/has-keys.guard';
import { hasTeamGuard } from './core/auth/guards/has-team.guard';
import { ALL_ROLES } from './shared/constants/roles';

export const routes: Routes = [
  {
    path: '',
    pathMatch: 'full',
    title: 'Login · Logos',
    loadComponent: () => import('./core/auth/pages/login/login').then(m => m.Login),
  },
  {
    path: 'usage',
    title: 'Usage · Logos',
    loadComponent: () => import('./features/public-stats/public-stats').then(m => m.PublicStats),
  },
  {
    path: '',
    canActivate: [authGuard],
    loadComponent: () => import('./core/layout/shell/shell').then(m => m.Shell),
    children: [
      { path: 'settings', title: 'Account settings · Logos', loadComponent: () => import('./features/account-settings/account-settings').then(m => m.AccountSettings) },
      { path: 'statistics',      title: 'Statistics · Logos',      data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/statistics/statistics').then(m => m.Statistics) },
      { path: 'models',         title: 'Models · Logos',           data: { roles: ALL_ROLES },                canActivate: [roleGuard, hasTeamGuard], loadComponent: () => import('./features/models/models').then(m => m.Models) },
      { path: 'models/:id/details', title: 'Model Details · Logos', data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/model-details/model-details').then(m => m.ModelDetails) },
      { path: 'models/:id/errors', redirectTo: 'models/:id/details', pathMatch: 'full' },
      { path: 'audit-log', title: 'Audit Log · Logos', data: { roles: ['logos_admin'] }, canActivate: [roleGuard], loadComponent: () => import('./features/audit-log/audit-log').then(m => m.AuditLog) },
      // The page had this address while it listed permission changes only. The filters in the address carry over.
      { path: 'permission-audit-log', redirectTo: 'audit-log', pathMatch: 'full' },
      { path: 'providers',      title: 'Providers · Logos',        data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/providers/providers').then(m => m.Providers) },
      { path: 'providers/:providerId/models', title: 'Model · Logos', data: { roles: ['logos_admin'] }, canActivate: [roleGuard], loadComponent: () => import('./features/providers/node-model/node-model').then(m => m.NodeModel) },
      { path: 'providers/:providerId/node-settings', title: 'Node settings · Logos', data: { roles: ['logos_admin'] }, canActivate: [roleGuard], loadComponent: () => import('./features/providers/node-settings/node-settings').then(m => m.NodeSettingsPage) },
      { path: 'deployments',    title: 'Deployments · Logos',      data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/deployments/deployments').then(m => m.Deployments) },
      { path: 'deployments/:id', title: 'Deployment · Logos',     data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/deployments/deployment-detail').then(m => m.DeploymentDetail) },
      { path: 'billing',        title: 'Billing · Logos',          data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/billing/billing').then(m => m.Billing) },
      { path: 'user-management', title: 'Users · Logos',           data: { roles: ['logos_admin', 'app_admin'] },   canActivate: [roleGuard], loadComponent: () => import('./features/user-management/user-management').then(m => m.UserManagement) },
      { path: 'team-management', title: 'Teams · Logos',           data: { roles: ['logos_admin', 'app_admin'] },   canActivate: [roleGuard], loadComponent: () => import('./features/team-management/team-management').then(m => m.TeamManagement) },
      { path: 'teams/:id',       title: 'Team · Logos',            data: { roles: ['logos_admin', 'app_admin'] },   canActivate: [roleGuard], loadComponent: () => import('./features/team-detail/team-detail').then(m => m.TeamDetail) },
      { path: 'agents/security/fleet', redirectTo: 'agents/security', pathMatch: 'full' },
      { path: 'agents/security/incidents', title: 'Security incidents · Logos', data: { roles: ['logos_admin'] }, canActivate: [roleGuard], loadComponent: () => import('./features/security-incidents/security-incidents').then(m => m.SecurityIncidents) },
      { path: 'agents/security',       title: 'Fleet security · Logos', data: { roles: ['logos_admin'] }, canActivate: [roleGuard], loadComponent: () => import('./features/fleet-security/fleet-security').then(m => m.FleetSecurity) },
      { path: 'agents',         title: 'Agent Sessions · Logos',   data: { roles: ['logos_admin'] },                canActivate: [roleGuard], loadComponent: () => import('./features/agents/agents').then(m => m.Agents) },
      { path: 'my-workspace',    title: 'My Workspace · Logos',    canActivate: [hasKeysGuard], loadComponent: () => import('./features/my-workspace/my-workspace').then(m => m.MyWorkspace) },
      { path: 'ai-tools',        title: 'AI Tools · Logos',         canActivate: [hasKeysGuard], loadComponent: () => import('./features/ai-tools/ai-tools').then(m => m.AiTools) },
      { path: 'batches',         title: 'Batches · Logos',          data: { roles: ['logos_admin', 'app_admin'] },   canActivate: [roleGuard, hasKeysGuard], loadComponent: () => import('./features/batches/batches').then(m => m.Batches) },
      { path: 'open-code',       redirectTo: 'ai-tools', pathMatch: 'full' },
      { path: 'claude-code',     redirectTo: 'ai-tools', pathMatch: 'full' },
      { path: 'no-access',       title: 'No Access · Logos',       loadComponent: () => import('./features/no-access/no-access').then(m => m.NoAccess) },
      { path: '**', redirectTo: 'my-workspace' },
    ],
  },
];
