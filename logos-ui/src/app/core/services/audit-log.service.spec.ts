import { TestBed } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { AuditLogService } from './audit-log.service';

describe('AuditLogService', () => {
  it('sends the filters and the cursor of the page before without empty parameters', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting()] });
    const http = TestBed.inject(HttpTestingController);
    const promise = TestBed.inject(AuditLogService).list({ type: 'permission', team_id: 42, api_key_id: 9,
      model_id: 3, from: '2026-11-12T10:00:00Z', provider_id: undefined }, '1796387696123456-1-99');
    const request = http.expectOne(req => req.url === '/api/admin/audit-events');
    expect(request.request.method).toBe('GET');
    expect(request.request.params.get('type')).toBe('permission');
    expect(request.request.params.get('team_id')).toBe('42');
    expect(request.request.params.get('api_key_id')).toBe('9');
    expect(request.request.params.get('model_id')).toBe('3');
    expect(request.request.params.get('from')).toBe('2026-11-12T10:00:00Z');
    expect(request.request.params.get('cursor')).toBe('1796387696123456-1-99');
    expect(request.request.params.get('limit')).toBe('25');
    expect(request.request.params.has('provider_id')).toBe(false);
    request.flush({ events: [], next_cursor: null });
    expect(await promise).toEqual({ events: [], next_cursor: null });
    http.verify();
  });

  it('asks for the newest page without a cursor', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting()] });
    const http = TestBed.inject(HttpTestingController);
    const promise = TestBed.inject(AuditLogService).list({});
    const request = http.expectOne(req => req.url === '/api/admin/audit-events');
    expect(request.request.params.has('cursor')).toBe(false);
    expect(request.request.params.has('type')).toBe(false);
    request.flush({ events: [], next_cursor: null });
    await promise;
    http.verify();
  });
});
