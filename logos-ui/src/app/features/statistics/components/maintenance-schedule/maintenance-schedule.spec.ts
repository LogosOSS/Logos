import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { ComponentFixture, TestBed } from '@angular/core/testing';
import { MaintenanceSchedule } from './maintenance-schedule';

const endpoint = '/api/logosdb/maintenance/window';
const window = { start: '05:00', end: '08:00', timezone: 'Europe/Berlin', benchmark_start_cutoff: '08:00' };

function setup() {
  TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting()] });
  const fixture = TestBed.createComponent(MaintenanceSchedule);
  const http = TestBed.inject(HttpTestingController);
  const root: HTMLElement = fixture.nativeElement;
  fixture.detectChanges();
  const hourly = http.expectOne('/api/public/stats?days=30');
  const current = http.expectOne(endpoint);
  expect(current.request.method).toBe('GET');
  return { fixture, http, root, hourly, current };
}

async function renderResponse(fixture: ComponentFixture<MaintenanceSchedule>) {
  await new Promise<void>(resolve => setTimeout(resolve, 0));
  fixture.detectChanges();
}

function editTime(input: HTMLInputElement, time: string) {
  input.value = time;
  input.dispatchEvent(new Event('input'));
}

describe('Global maintenance schedule', () => {
  afterEach(() => TestBed.inject(HttpTestingController).verify());

  it('displays the shared hourly chart and saves a validated daily window', async () => {
    const { fixture, http, root, hourly, current } = setup();
    current.flush({ window });
    hourly.flush({ local_request_arrivals: { hours: [{ hour: 5, regular: 16, agent: 0, benchmark: 0 }] } });
    await renderResponse(fixture);
    const [start, end] = root.querySelectorAll<HTMLInputElement>('input[type=time]');
    const save = root.querySelector<HTMLButtonElement>('button[type=submit]')!;
    expect(root.querySelector('app-public-stats-hourly button')?.getAttribute('aria-label')).toContain('16 requests');
    expect(save.disabled).toBe(true);
    editTime(end, '05:10');
    fixture.detectChanges();
    expect(save.disabled).toBe(true);
    expect(root.textContent).toContain('more than 10 minutes');
    editTime(start, '03:30');
    fixture.detectChanges();
    expect(save.disabled).toBe(false);
    save.click();
    const update = http.expectOne(endpoint);
    expect(update.request.method).toBe('PUT');
    expect(update.request.body).toEqual({ start: '03:30', end: '05:10', expected_start: '05:00', expected_end: '08:00' });
    update.flush({ window: { ...window, start: '03:30', end: '05:10', benchmark_start_cutoff: '05:10' } });
    await renderResponse(fixture);
    expect(save.disabled).toBe(true);
    expect(root.textContent).toContain('Maintenance window saved');
  });

  it('reloads a concurrent change without overwriting it, even when the chart is unavailable', async () => {
    const { fixture, http, root, hourly, current } = setup();
    hourly.flush(null, { status: 503, statusText: 'Unavailable' });
    current.flush({ window });
    await renderResponse(fixture);
    const start = root.querySelector<HTMLInputElement>('input[type=time]')!;
    const save = root.querySelector<HTMLButtonElement>('button[type=submit]')!;
    editTime(start, '04:00');
    fixture.detectChanges();
    save.click();
    http.expectOne(endpoint).flush(null, { status: 409, statusText: 'Conflict' });
    await renderResponse(fixture);
    http.expectOne(endpoint).flush({ window: { ...window, start: '02:00' } });
    await renderResponse(fixture);
    expect(start.value).toBe('02:00');
    expect(save.disabled).toBe(true);
    expect(root.textContent).toContain('window changed while you were editing');
    expect(root.textContent).toContain('Could not load hourly requests');
  });
  it('can retry loading and saving the window without discarding edited times', async () => {
    const { fixture, http, root, hourly, current } = setup();
    current.flush(null, { status: 503, statusText: 'Unavailable' });
    hourly.flush({ local_request_arrivals: { hours: [] } });
    await renderResponse(fixture);
    expect(root.textContent).toContain('Could not load the maintenance window');
    expect(root.textContent).toContain('No hourly average');
    root.querySelector<HTMLButtonElement>('.btn-secondary')!.click();
    http.expectOne(endpoint).flush({ window });
    await renderResponse(fixture);

    const start = root.querySelector<HTMLInputElement>('input[type=time]')!;
    const save = root.querySelector<HTMLButtonElement>('button[type=submit]')!;
    editTime(start, '04:30');
    fixture.detectChanges();
    save.click();
    http.expectOne(endpoint).flush(null, { status: 503, statusText: 'Unavailable' });
    await renderResponse(fixture);
    expect(root.textContent).toContain('Could not save');
    expect(start.value).toBe('04:30');
    expect(save.disabled).toBe(false);
  });

});
