import { TestBed } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { StatisticsService } from './statistics.service';

describe('request feed REST filters', () => {
  it('sends all filter dimensions and the keyset cursor together', async () => {
    TestBed.configureTestingModule({
      providers: [provideHttpClient(), provideHttpClientTesting()],
    });
    const http = TestBed.inject(HttpTestingController);
    const page = TestBed.inject(StatisticsService).getLatestRequests(
      'start',
      'end',
      10,
      {
        userId: 1,
        teamId: 2,
        providerId: 3,
        providerType: 'cloud',
        apiKeyId: 7,
        errorsOnly: true,
        status: 'error',
        modelIds: [4, 5],
        providerIds: [3, 6],
      },
      { ts: 'cursor-time', request_id: 'cursor-request' },
    );
    const request = http.expectOne('/api/logosdb/latest_requests');
    expect(request.request.method).toBe('QUERY');
    expect(request.request.body).toEqual({
      start: 'start',
      end: 'end',
      limit: 10,
      user_id: 1,
      team_id: 2,
      provider_id: 3,
      provider_type: 'cloud',
      api_key_id: 7,
      errors_only: true,
      status: 'error',
      model_ids: [4, 5],
      provider_ids: [3, 6],
      cursor_ts: 'cursor-time',
      cursor_id: 'cursor-request',
    });
    request.flush({ requests: [], total: 0, has_more: false, next_cursor: null });
    expect((await page).total).toBe(0);
    http.verify();
  });
});

describe('maintenance API', () => {
  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [provideHttpClient(), provideHttpClientTesting()],
    });
  });

  afterEach(() => TestBed.inject(HttpTestingController).verify());

  it('reads maintenance status through the webservice route', async () => {
    const http = TestBed.inject(HttpTestingController);
    const result = TestBed.inject(StatisticsService).getMaintenanceStatus();
    const request = http.expectOne('/api/logosdb/maintenance');
    expect(request.request.method).toBe('GET');
    const status = { free: true, limit: 1, calibrations: [], benchmarks: [], recoveries: [] };
    request.flush(status);
    expect(await result).toEqual(status);
  });

  it('releases a calibration claim through the webservice route', async () => {
    const http = TestBed.inject(HttpTestingController);
    const result = TestBed.inject(StatisticsService).releaseCalibrationClaim(12, 'claim-1');
    const request = http.expectOne('/api/logosdb/maintenance/release_calibration');
    expect(request.request.method).toBe('POST');
    expect(request.request.body).toEqual({ provider_id: 12, claim_token: 'claim-1' });
    request.flush({ released: true, forced: false });
    expect(await result).toEqual({ released: true, forced: false });
  });

  it('releases the selected node deployment through the admin maintenance route', async () => {
    const http = TestBed.inject(HttpTestingController);
    const result = TestBed.inject(StatisticsService).releaseNodeMaintenance(12, 'deploy-1');
    const request = http.expectOne('/api/logosdb/maintenance/release_node');
    expect(request.request.method).toBe('POST');
    expect(request.request.body).toEqual({ provider_id: 12, deployment_id: 'deploy-1' });
    request.flush({ released: true });
    expect(await result).toEqual({ released: true });
  });

  it.each([false, true])('posts the deployment and force=%s', async (force) => {
    const http = TestBed.inject(HttpTestingController);
    const result = TestBed.inject(StatisticsService).releaseRecovery(31, force);
    const request = http.expectOne('/api/logosdb/maintenance/release_recovery');
    expect(request.request.method).toBe('POST');
    expect(request.request.body).toEqual({ model_provider_id: 31, force });
    request.flush({ released: true, forced: force });
    expect((await result).forced).toBe(force);
  });
});

describe('manual lane calibration API', () => {
  beforeEach(() => TestBed.configureTestingModule({
    providers: [provideHttpClient(), provideHttpClientTesting()],
  }));

  afterEach(() => TestBed.inject(HttpTestingController).verify());

  it.each([undefined, 8192])('sends the cache override only when set (%s)', async (mib) => {
    const http = TestBed.inject(HttpTestingController);
    const pending = TestBed.inject(StatisticsService).addLane(7, 'model', mib);
    const request = http.expectOne({ method: 'POST', url: '/api/logosdb/providers/logosnode/lanes/add' });
    const lane = mib === undefined ? { model: 'model' } : { model: 'model', kv_cache_mib: mib };
    expect(request.request.body).toEqual({ provider_id: 7, lane });
    request.flush(null);
    await pending;
  });

  it('passes the accepted load ID when asking about a specific copy', async () => {
    const http = TestBed.inject(HttpTestingController);
    const service = TestBed.inject(StatisticsService);
    const pending = service.addLane(7, 'model');
    http.expectOne('/api/logosdb/providers/logosnode/lanes/add')
      .flush({ status: 'accepted', load_id: 'copy-1' }, { status: 202, statusText: 'Accepted' });
    const load = await pending;
    const outcome = service.getLaneLoadStatus(7, 'model', load?.load_id);
    const request = http.expectOne('/api/logosdb/providers/logosnode/lanes/load_status?load_id=copy-1');
    expect(request.request.method).toBe('POST');
    expect(request.request.body).toEqual({ provider_id: 7, model: 'model' });
    request.flush({ status: 'running', load_id: 'copy-1' });
    expect((await outcome).load_id).toBe('copy-1');
  });

  it('keeps the model-only lookup when the server did not assign a load ID', async () => {
    const http = TestBed.inject(HttpTestingController);
    const outcome = TestBed.inject(StatisticsService).getLaneLoadStatus(7, 'model');
    const request = http.expectOne('/api/logosdb/providers/logosnode/lanes/load_status');
    expect(request.request.body).toEqual({ provider_id: 7, model: 'model' });
    request.flush({ status: 'unknown' });
    expect((await outcome).status).toBe('unknown');
  });

  it('requests calibration for the selected worker', async () => {
    const http = TestBed.inject(HttpTestingController);
    const pending = TestBed.inject(StatisticsService).getLaneKvInsights(7, 'org/model-a');
    const request = http.expectOne({ method: 'POST', url: '/api/logosdb/node_config/insights?laneModel=org/model-a' });
    expect(request.request.body).toEqual({ provider_id: 7 });
    request.flush({ models: [] });
    expect((await pending).models).toEqual([]);
  });
});
