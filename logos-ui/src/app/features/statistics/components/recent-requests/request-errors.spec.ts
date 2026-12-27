import { ComponentFixture, TestBed } from '@angular/core/testing';
import { StatisticsService } from '../../services/statistics.service';
import { RequestItem } from '../../statistics.models';
import { RecentRequests } from './recent-requests';

describe('Recent request errors', () => {
  let fixture: ComponentFixture<RecentRequests>;
  let getRequestPayloads: ReturnType<typeof vi.fn>;
  const message =
    'The provider could not complete this request because the model exceeded its context window.\n' +
    '<script>Provider details must remain plain text.</script> Retry with a shorter prompt.';
  const failedRequest: RequestItem = {
    request_id: 'failed-request',
    model_name: 'model-a',
    provider_name: 'cloud-provider',
    is_cloud: true,
    status: 'error',
    timestamp: '2026-09-30T10:00:00Z',
    duration: 1,
    cold_start: false,
    enqueue_ts: '2026-09-30T10:00:00Z',
    scheduled_ts: '2026-09-30T10:00:01Z',
    request_complete_ts: '2026-09-30T10:00:02Z',
    queue_seconds: 1,
    total_seconds: 2,
    initial_priority: null,
    priority_when_scheduled: null,
    queue_depth_at_enqueue: null,
    error_message: message,
    team_name: null,
    username: null,
    full_name: null,
    api_key_name: null,
    api_key_type: null,
    environment: null,
    prompt_tokens: null,
    completion_tokens: null,
    total_tokens: null,
    cost_microcents: null,
  };

  beforeEach(async () => {
    getRequestPayloads = vi.fn();
    await TestBed.configureTestingModule({
      imports: [RecentRequests],
      providers: [{ provide: StatisticsService, useValue: { getRequestPayloads } }],
    }).compileComponents();
    fixture = TestBed.createComponent(RecentRequests);
    setRequests([failedRequest]);
  });

  afterEach(() => fixture.destroy());

  function setRequests(requests: RequestItem[]): void {
    fixture.componentRef.setInput('liveRequests', requests);
    fixture.detectChanges();
  }

  it('shows the full multiline error as plain text without fetching request content', () => {
    const card = fixture.nativeElement.querySelector('.rr-card');
    expect(card.querySelector('.rr-card__error-message')?.textContent).toBe(message);
    expect(card.querySelector('script')).toBeNull();
    expect(getRequestPayloads).not.toHaveBeenCalled();
  });

  it('updates the visible error when the live feed updates the same request', () => {
    const updatedMessage = `${message}\nAdditional provider diagnostics.`;
    setRequests([{ ...failedRequest, error_message: updatedMessage }]);
    expect(fixture.nativeElement.querySelector('.rr-card__error-message')?.textContent).toBe(updatedMessage);
    expect(getRequestPayloads).not.toHaveBeenCalled();
  });

  it('shows error details only for completed failed requests with a message', () => {
    setRequests([
      failedRequest,
      { ...failedRequest, request_id: 'no-message', error_message: null },
      { ...failedRequest, request_id: 'successful', status: 'success' },
      { ...failedRequest, request_id: 'running', request_complete_ts: null },
    ]);
    expect(fixture.nativeElement.querySelectorAll('.rr-card__error-message')).toHaveLength(1);
  });
});
