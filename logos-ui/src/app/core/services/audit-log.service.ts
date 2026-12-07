import { inject, Injectable } from '@angular/core';
import { HttpClient, HttpParams } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import { AuditFilters, AuditPage, AuditSources } from '../../shared/models/audit-log.model';

/**
 * The Audit Log: the permission changes and the deployments in one history, newest first. The deployments are the ones
 * of this environment and a copy of the ones of other environments, if any are set.
 */
@Injectable({ providedIn: 'root' })
export class AuditLogService {
  private readonly http = inject(HttpClient);

  /** One page. `cursor` is the `next_cursor` of the page before; without it the page is the newest. */
  list(filters: AuditFilters, cursor?: string, limit = 25): Promise<AuditPage> {
    let params = new HttpParams().set('limit', limit);
    for (const [key, value] of Object.entries(filters)) {
      if (value !== undefined) params = params.set(key, value);
    }
    if (cursor !== undefined) params = params.set('cursor', cursor);
    return firstValueFrom(this.http.get<AuditPage>('/api/admin/audit-events', { params }));
  }

  /** The name of this environment, the other environments that it keeps a copy of, and how the last read of each went. */
  sources(): Promise<AuditSources> {
    return firstValueFrom(this.http.get<AuditSources>('/api/admin/audit-events/sources'));
  }
}
