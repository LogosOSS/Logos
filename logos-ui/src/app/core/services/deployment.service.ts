import { Injectable, inject } from '@angular/core';
import { HttpClient, HttpParams } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import {
  BuildList,
  DeployerCreated,
  KeyedDeployerKind,
  DeploymentOverview,
  DeploymentPlan,
  TagCheck,
} from '../../shared/models/deployment.model';

/** The page Deployments: history, starting and abandoning a deployment, and the deployers of this Logos. */
@Injectable({ providedIn: 'root' })
export class DeploymentService {
  private http = inject(HttpClient);
  private static readonly BASE = '/api/deployments';

  getOverview(): Promise<DeploymentOverview> {
    return firstValueFrom(this.http.get<DeploymentOverview>(`${DeploymentService.BASE}/overview`));
  }

  getPlans(limit = 50): Promise<DeploymentPlan[]> {
    const params = new HttpParams().set('limit', limit);
    return firstValueFrom(
      this.http.get<DeploymentPlan[]>(`${DeploymentService.BASE}/plans`, { params }),
    );
  }

  getPlan(id: string): Promise<DeploymentPlan> {
    return firstValueFrom(this.http.get<DeploymentPlan>(`${DeploymentService.BASE}/plans/${id}`));
  }

  /** The published builds. `refresh` makes Logos read them again instead of using its last list. */
  getBuilds(refresh = false): Promise<BuildList> {
    const params = new HttpParams().set('refresh', refresh);
    return firstValueFrom(this.http.get<BuildList>(`${DeploymentService.BASE}/builds`, { params }));
  }

  /** What a deployment of the tag would do. Starts nothing. */
  checkTag(tag: string): Promise<TagCheck> {
    const params = new HttpParams().set('tag', tag);
    return firstValueFrom(this.http.get<TagCheck>(`${DeploymentService.BASE}/check`, { params }));
  }

  startPlan(tag: string): Promise<DeploymentPlan> {
    return firstValueFrom(this.http.post<DeploymentPlan>(`${DeploymentService.BASE}/plans`, { tag }));
  }

  abandonPlan(id: string): Promise<DeploymentPlan> {
    return firstValueFrom(
      this.http.post<DeploymentPlan>(`${DeploymentService.BASE}/plans/${id}/abandon`, {}),
    );
  }

  /** GPU workers enroll with their existing provider credentials. */
  createDeployer(name: string, kind: KeyedDeployerKind): Promise<DeployerCreated> {
    return firstValueFrom(
      this.http.post<DeployerCreated>(`${DeploymentService.BASE}/deployers`, { name, kind }),
    );
  }

  replaceDeployerKey(id: string): Promise<DeployerCreated> {
    return firstValueFrom(
      this.http.post<DeployerCreated>(`${DeploymentService.BASE}/deployers/${id}/key`, {}),
    );
  }

  deleteDeployer(id: string): Promise<void> {
    return firstValueFrom(this.http.delete<void>(`${DeploymentService.BASE}/deployers/${id}`));
  }
}
