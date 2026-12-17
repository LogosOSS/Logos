import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ModelRequests } from './model-requests';
import {
  ModelLicense,
  ModelRequest,
  ModelRequestService,
} from '../../core/services/model-request.service';
import { AuthService } from '../../core/auth/services/auth.service';
import { ModelManagementService } from '../../core/services/model-management.service';

const makeRequest = (overrides: Partial<ModelRequest> = {}): ModelRequest => ({
  id: 1,
  name: 'gpt-5',
  request_count: 1,
  has_voted: false,
  is_gated: null,
  first_requesting_team: null,
  license_status: 'pending',
  license_approved: false,
  status: 'pending',
  ...overrides,
});

const makeLicense = (overrides: Partial<ModelLicense> = {}): ModelLicense => ({
  status: 'available',
  license_id: 'apache-2.0',
  license_text: 'Apache License 2.0',
  use_policy_file: null,
  use_policy_text: null,
  approved: false,
  approved_at: null,
  ...overrides,
});

/** Let the fire-and-forget license load of the open dialog settle. */
const tick = () => new Promise((resolve) => setTimeout(resolve, 0));

/**
 * Wrap rows in the listing shape the webservice reports: the models, and
 * whether the Logos admin still records license acceptances (on by default).
 */
const listResponse = (models: ModelRequest[], requireApproval = true) => ({
  models,
  require_admin_license_approval: requireApproval,
});

const makeUser = (teams: { id: number; name: string }[]) => ({
  user_id: 1,
  username: 'testuser',
  prename: 'Test',
  name: 'User',
  email: 'test@test.com',
  role: 'app_developer',
  teams,
});

/** The catalogue behind the name field's suggestions; empty unless a test sets names. */
const modelServiceMock = (names: string[] = []) => ({
  getModels: vi.fn().mockResolvedValue(names.map((name, index) => ({ id: index + 1, name }))),
});

describe('ModelRequests', () => {
  let page: ModelRequests;
  let list: ReturnType<typeof vi.fn>;
  let vote: ReturnType<typeof vi.fn>;
  let undoVote: ReturnType<typeof vi.fn>;
  let recheckGated: ReturnType<typeof vi.fn>;
  let getLicense: ReturnType<typeof vi.fn>;
  let approveLicense: ReturnType<typeof vi.fn>;

  const serviceMock = () => ({
    list,
    vote,
    undoVote,
    recheckGated,
    getLicense,
    approveLicense,
  });

  beforeEach(async () => {
    list = vi.fn().mockResolvedValue(listResponse([]));
    vote = vi.fn().mockResolvedValue(makeRequest({ has_voted: true }));
    undoVote = vi.fn().mockResolvedValue(makeRequest({ request_count: 0, has_voted: false }));
    recheckGated = vi.fn().mockResolvedValue(undefined);
    getLicense = vi.fn().mockResolvedValue(makeLicense());
    approveLicense = vi.fn().mockResolvedValue(
      makeLicense({ approved: true, approved_at: '2026-11-10T12:00:00Z' }),
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: ModelRequestService, useValue: serviceMock() },
        { provide: ModelManagementService, useValue: modelServiceMock() },
        {
          provide: AuthService,
          useValue: {
            currentUser: signal(makeUser([{ id: 2001, name: 'test-team' }])),
            role: signal('app_developer'),
          },
        },
      ],
    });
    page = TestBed.runInInjectionContext(() => new ModelRequests());
    await page.ngOnInit();
  });

  it('preselects the caller’s first team', async () => {
    expect(page.teamId()).toBe(2001);
  });

  it('loads the running list of requests', async () => {
    list.mockResolvedValue(listResponse([makeRequest({ name: 'gpt-5', request_count: 2 })]));
    await page.refresh();
    expect(page.requests().map((r) => r.name)).toEqual(['gpt-5']);
    expect(page.loading()).toBe(false);
  });

  it('reports a load failure instead of crashing', async () => {
    list.mockRejectedValue(new Error('down'));
    await page.refresh();
    expect(page.error()).toBe('Could not load model requests.');
    expect(page.requests()).toEqual([]);
  });

  it('renders the stored list first and reloads it after the recheck', async () => {
    // The recheck is a slow remote scan, so it must not hold the (local)
    // list back: the stored rows render first, the verdicts reload after.
    const order: string[] = [];
    list.mockImplementation(async () => {
      order.push('list');
      return listResponse([]);
    });
    recheckGated.mockImplementationOnce(async () => {
      order.push('recheck');
    });
    await page.refresh();
    expect(order).toEqual(['list', 'recheck', 'list']);
  });

  it('still loads the list when the recheck fails', async () => {
    recheckGated.mockRejectedValueOnce(new Error('Hub down'));
    list.mockResolvedValue(listResponse([makeRequest({ name: 'gpt-5' })]));
    await page.refresh();
    expect(page.requests().map((r) => r.name)).toEqual(['gpt-5']);
    expect(page.error()).toBeNull();
  });

  it('votes for a typed model and team, trimming and clearing the field on success', async () => {
    page.name.set('  gpt-5  ');
    await page.submit();
    expect(vote).toHaveBeenCalledWith('gpt-5', 2001);
    expect(page.name()).toBe('');
    expect(page.notice()).toContain('gpt-5');
  });

  it('submits for the switched team', async () => {
    page.onTeamChange('2002');
    expect(page.teamId()).toBe(2002);
    page.name.set('gpt-5');
    await page.submit();
    expect(vote).toHaveBeenCalledWith('gpt-5', 2002);
  });

  it('ignores an empty submission', async () => {
    page.name.set('   ');
    await page.submit();
    expect(vote).not.toHaveBeenCalled();
    expect(undoVote).not.toHaveBeenCalled();
  });

  it('ignores a submission while no team is selected', async () => {
    page.onTeamChange('');
    page.name.set('gpt-5');
    await page.submit();
    expect(vote).not.toHaveBeenCalled();
  });

  it('casts a vote on an unvoted listed model', async () => {
    await page.toggle(makeRequest({ id: 2, name: 'llama', request_count: 0, has_voted: false }));
    expect(vote).toHaveBeenCalledWith('llama', 2001);
    expect(undoVote).not.toHaveBeenCalled();
  });

  it('undoes a vote on a listed model the caller already voted for', async () => {
    await page.toggle(makeRequest({ id: 2, name: 'llama', request_count: 1, has_voted: true }));
    expect(undoVote).toHaveBeenCalledWith('llama');
    expect(vote).not.toHaveBeenCalled();
  });

  it('surfaces the backend error in the failure modal and keeps the typed name', async () => {
    vote.mockRejectedValueOnce({ error: { error: 'This model is already available in Logos.' } });
    page.name.set('gpt-4');
    await page.submit();
    // Vote failures go to the modal, not the inline load-error line ...
    expect(page.voteError()).toBe('This model is already available in Logos.');
    expect(page.error()).toBeNull();
    // ... and the field is kept so the user can correct the name instead of retyping.
    expect(page.name()).toBe('gpt-4');
  });

  it('clears the failure modal when closed', async () => {
    vote.mockRejectedValueOnce({ error: { error: 'This model is already available in Logos.' } });
    page.name.set('gpt-4');
    await page.submit();
    expect(page.voteError()).not.toBeNull();
    page.closeVoteError();
    expect(page.voteError()).toBeNull();
  });

  it('maps each lifecycle status to its label and colour class', () => {
    expect(page.statusLabel(makeRequest({ status: 'gated' }))).toBe('Gated');
    expect(page.statusLabel(makeRequest({ status: 'pending' }))).toBe('License pending');
    expect(page.statusLabel(makeRequest({ status: 'accepted' }))).toBe('License accepted');
    expect(page.statusLabel(makeRequest({ status: 'calibration_running' }))).toBe('Calibration running');
    expect(page.statusLabel(makeRequest({ status: 'calibration_failed' }))).toBe('Calibration failed');
    expect(page.statusClass(makeRequest({ status: 'gated' }))).toBe('request-status request-status--gated');
    expect(page.statusClass(makeRequest({ status: 'pending' }))).toBe('request-status request-status--pending');
    expect(page.statusClass(makeRequest({ status: 'accepted' }))).toBe('request-status request-status--accepted');
    expect(page.statusClass(makeRequest({ status: 'calibration_running' })))
      .toBe('request-status request-status--calibration_running');
    expect(page.statusClass(makeRequest({ status: 'calibration_failed' })))
      .toBe('request-status request-status--calibration_failed');
  });

  it('suggests similar catalogue and requested names and inserts the picked one', async () => {
    TestBed.resetTestingModule();
    list.mockResolvedValue(listResponse([makeRequest({ name: 'acme/asked-model' })]));
    await TestBed.configureTestingModule({
      providers: [
        { provide: ModelRequestService, useValue: serviceMock() },
        { provide: ModelManagementService, useValue: modelServiceMock(['openai/gpt-5', 'meta-llama/llama-3']) },
        {
          provide: AuthService,
          useValue: { currentUser: signal(makeUser([])), role: signal('logos_admin') },
        },
      ],
    });
    const local = TestBed.runInInjectionContext(() => new ModelRequests());
    await local.ngOnInit();

    // Catalogue models and current requests both feed the suggestions.
    local.onNameInput('gpt');
    expect(local.suggestions()).toEqual(['openai/gpt-5']);
    local.onNameInput('acme');
    expect(local.suggestions()).toEqual(['acme/asked-model']);
    local.onNameInput('llama');
    expect(local.suggestions()).toEqual(['meta-llama/llama-3']);
    // An exact match is not a "similar" suggestion.
    local.onNameInput('openai/gpt-5');
    expect(local.suggestions()).toEqual([]);

    // Clicking a result inserts it into the field and closes the list.
    local.onNameInput('gpt');
    local.onNameFocus();
    expect(local.suggestOpen()).toBe(true);
    local.pickSuggestion('openai/gpt-5');
    expect(local.name()).toBe('openai/gpt-5');
    expect(local.suggestOpen()).toBe(false);
  });

  it('does nothing for a caller without teams', async () => {
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: ModelRequestService, useValue: serviceMock() },
        { provide: ModelManagementService, useValue: modelServiceMock() },
        {
          provide: AuthService,
          useValue: {
            currentUser: signal(makeUser([])),
            role: signal('logos_admin'),
          },
        },
      ],
    });
    page = TestBed.runInInjectionContext(() => new ModelRequests());
    await page.ngOnInit();
    expect(page.teamId()).toBeNull();
    page.name.set('gpt-5');
    await page.submit();
    expect(vote).not.toHaveBeenCalled();
  });

  it('loads the stored license when the license dialog opens', async () => {
    const row = makeRequest({ id: 3, name: 'llama', license_status: 'available' });
    page.openLicenseDialog(row);
    expect(page.license()).toBeNull();
    expect(page.licenseLoading()).toBe(true);
    await tick();
    expect(getLicense).toHaveBeenCalledWith(3);
    expect(page.license()).toEqual(makeLicense());
    expect(page.acceptChecked()).toBe(false);
    expect(page.licenseLoading()).toBe(false);
  });

  it('surfaces a license load failure in the dialog', async () => {
    getLicense.mockRejectedValueOnce({ error: { error: 'Unknown requested model.' } });
    page.openLicenseDialog(makeRequest({ id: 3 }));
    await tick();
    expect(page.licenseError()).toBe('Unknown requested model.');
    expect(page.license()).toBeNull();
  });

  it('discards a license load that outlives the dialog', async () => {
    let resolveLoad: (license: ModelLicense) => void;
    getLicense.mockImplementationOnce(
      () => new Promise<ModelLicense>((resolve) => { resolveLoad = resolve; }),
    );
    page.openLicenseDialog(makeRequest({ id: 3, name: 'llama' }));
    page.closeLicenseDialog();
    resolveLoad!(makeLicense());
    await tick();
    expect(page.license()).toBeNull();
    expect(page.licenseError()).toBeNull();
    expect(page.licenseLoading()).toBe(false);
  });

  it('discards a stale load when the dialog switches models', async () => {
    let resolveFirst: (license: ModelLicense) => void;
    getLicense.mockImplementationOnce(
      () => new Promise<ModelLicense>((resolve) => { resolveFirst = resolve; }),
    );
    page.openLicenseDialog(makeRequest({ id: 3, name: 'llama' }));
    page.openLicenseDialog(makeRequest({ id: 4, name: 'gpt' }));
    // The first model's answer lands after the second model's: it must not
    // replace what the open dialog now shows.
    resolveFirst!(makeLicense({ license_id: 'apache-2.0' }));
    await tick();
    expect(page.license()).toEqual(makeLicense());
    expect(getLicense).toHaveBeenCalledWith(3);
    expect(getLicense).toHaveBeenCalledWith(4);
  });

  it('records the acceptance only with the checkbox set, then closes', async () => {
    const row = makeRequest({ id: 3, name: 'llama', license_status: 'available' });
    page.openLicenseDialog(row);
    await tick();
    await page.acceptLicense();
    expect(approveLicense).not.toHaveBeenCalled();
    expect(page.licenseTarget()).toBe(row);

    page.acceptChecked.set(true);
    await page.acceptLicense();
    expect(approveLicense).toHaveBeenCalledWith(3);
    expect(page.licenseTarget()).toBeNull();
    expect(page.notice()).toContain('accepted');
  });

  it('keeps the dialog open on a failed acceptance', async () => {
    approveLicense.mockRejectedValueOnce({
      error: { error: 'The license agreement cannot be accepted: no license information is available for this model yet.' },
    });
    page.openLicenseDialog(makeRequest({ id: 3, name: 'llama' }));
    await tick();
    page.acceptChecked.set(true);
    await page.acceptLicense();
    expect(page.licenseTarget()).not.toBeNull();
    expect(page.licenseError()).toBe(
      'The license agreement cannot be accepted: no license information is available for this model yet.',
    );
  });

  it('reports the flag title per license state', () => {
    expect(page.licenseFlagTitle(makeRequest({ license_status: 'available' }))).toBe(
      'License agreement not accepted yet',
    );
    expect(page.licenseFlagTitle(makeRequest({ license_status: 'no_license' }))).toBe(
      'No license information found on Hugging Face',
    );
    expect(page.licenseFlagTitle(makeRequest({ license_status: 'pending', is_gated: true }))).toBe(
      'The model is gated — its license can only be fetched once Hugging Face grants access',
    );
    expect(page.licenseFlagTitle(makeRequest({ license_status: 'pending', is_gated: false }))).toBe(
      'The license has not been fetched yet',
    );
  });
});

describe('the gated model flag', () => {
  const GATED = makeRequest({ id: 7, name: 'meta-llama/llama-3.1-8b', is_gated: true });
  const OPEN = makeRequest({ id: 8, name: 'openai/gpt-5', is_gated: false });

  /**
   * A rendered page (the flag's role/gated gating lives in the template),
   * listing one gated and one open request.
   */
  async function renderPage(role: 'logos_admin' | 'app_developer') {
    TestBed.resetTestingModule();
    await TestBed.configureTestingModule({
      imports: [ModelRequests],
      providers: [
        { provide: ModelManagementService, useValue: modelServiceMock() },
        {
          provide: ModelRequestService,
          useValue: {
            list: vi.fn().mockResolvedValue(listResponse([GATED, OPEN])),
            vote: vi.fn(),
            undoVote: vi.fn(),
            recheckGated: vi.fn().mockResolvedValue(undefined),
            getLicense: vi.fn().mockResolvedValue(makeLicense({ status: 'pending', license_id: null, license_text: null })),
            approveLicense: vi.fn(),
          },
        },
        {
          provide: AuthService,
          useValue: { currentUser: signal(makeUser([])), role: signal(role) },
        },
      ],
    }).compileComponents();
    const fx = TestBed.createComponent(ModelRequests);
    fx.detectChanges();
    // Let the async list load settle, then render the loaded rows.
    await new Promise((resolve) => setTimeout(resolve, 0));
    fx.detectChanges();
    return fx;
  }

  it('flags a gated model for the Logos admin and nothing else', async () => {
    const fx = await renderPage('logos_admin');
    const flags = fx.nativeElement.querySelectorAll('.gated-flag');
    expect(flags).toHaveLength(1);
    expect(flags[0].title).toBe('Model repository is gated');
    expect(flags[0].closest('td')?.textContent).toContain('meta-llama/llama-3.1-8b');
    fx.destroy();
  });

  it('stays out for roles that cannot accept the license', async () => {
    const fx = await renderPage('app_developer');
    expect(fx.nativeElement.querySelectorAll('.gated-flag')).toHaveLength(0);
    fx.destroy();
  });

  it('opens the license dialog on click and the Hugging Face page from it', async () => {
    const fx = await renderPage('logos_admin');
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      (fx.nativeElement.querySelector('.gated-flag') as HTMLButtonElement).click();
      fx.detectChanges();

      // The dialog renders into the overlay container, outside the component.
      expect(document.body.textContent).toContain(
        "You have to accept this gated model's conditions on Hugging Face to access its files and content.",
      );
      // Acceptance is an access request, not an instant grant — say so.
      expect(document.body.textContent).toContain(
        "The repository owner must still approve the access request.",
      );
      const confirm = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Go to Hugging Face',
      );
      expect(confirm).toBeDefined();

      confirm!.click();
      fx.detectChanges();
      expect(openSpy).toHaveBeenCalledWith(
        'https://huggingface.co/meta-llama/llama-3.1-8b',
        '_blank',
        'noopener,noreferrer',
      );
      expect(fx.componentInstance.gatedTarget()).toBeNull();
    } finally {
      openSpy.mockRestore();
      fx.destroy();
      // A dialog closed mid-test may still be running its exit animation;
      // drop the overlay so it cannot leak into the next test's button search.
      document.querySelector('cdk-overlay-container')?.remove();
    }
  });

  it('dismisses the dialog without opening a tab on cancel', async () => {
    const fx = await renderPage('logos_admin');
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      (fx.nativeElement.querySelector('.gated-flag') as HTMLButtonElement).click();
      fx.detectChanges();
      const cancel = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Cancel',
      );
      expect(cancel).toBeDefined();

      cancel!.click();
      fx.detectChanges();
      expect(openSpy).not.toHaveBeenCalled();
      expect(fx.componentInstance.gatedTarget()).toBeNull();
    } finally {
      openSpy.mockRestore();
      fx.destroy();
      document.querySelector('cdk-overlay-container')?.remove();
    }
  });
});

describe('the license agreement column', () => {
  const OPEN_OPEN = makeRequest({
    id: 11,
    name: 'openai/gpt-5',
    is_gated: false,
    license_status: 'available',
  });
  const OPEN_ACCEPTED = makeRequest({
    id: 12,
    name: 'mistral/mistral-7b',
    is_gated: false,
    license_status: 'available',
    license_approved: true,
  });
  const GATED = makeRequest({
    id: 13,
    name: 'meta-llama/llama-3.1-8b',
    is_gated: true,
    license_status: 'pending',
  });

  const LICENSES: Record<number, ModelLicense> = {
    [OPEN_OPEN.id]: makeLicense({
      status: 'available',
      license_id: 'apache-2.0',
      license_text: 'Apache License 2.0 — full text',
      use_policy_file: 'USE_POLICY.md',
      use_policy_text: 'Community Use Policy — full text',
    }),
    [OPEN_ACCEPTED.id]: makeLicense({
      status: 'available',
      license_id: 'mit',
      license_text: 'MIT License',
      approved: true,
      approved_at: '2026-11-10T12:00:00Z',
    }),
    [GATED.id]: makeLicense({
      status: 'pending',
      license_id: null,
      license_text: null,
    }),
  };

  const serviceMock = () => ({
    list: vi.fn().mockResolvedValue(listResponse([OPEN_OPEN, OPEN_ACCEPTED, GATED])),
    vote: vi.fn(),
    undoVote: vi.fn(),
    recheckGated: vi.fn().mockResolvedValue(undefined),
    getLicense: vi.fn(async (id: number) => LICENSES[id]),
    approveLicense: vi.fn(async (id: number) => ({
      ...LICENSES[id],
      approved: true,
      approved_at: '2026-11-10T12:00:00Z',
    })),
  });

  async function renderPage(role: 'logos_admin' | 'app_developer') {
    const service = serviceMock();
    TestBed.resetTestingModule();
    await TestBed.configureTestingModule({
      imports: [ModelRequests],
      providers: [
        { provide: ModelRequestService, useValue: service },
        { provide: ModelManagementService, useValue: modelServiceMock() },
        {
          provide: AuthService,
          useValue: { currentUser: signal(makeUser([])), role: signal(role) },
        },
      ],
    }).compileComponents();
    const fx = TestBed.createComponent(ModelRequests);
    fx.detectChanges();
    await new Promise((resolve) => setTimeout(resolve, 0));
    fx.detectChanges();
    return { fx, service };
  }

  const rowOf = (fx: { nativeElement: HTMLElement }, name: string) =>
    [...fx.nativeElement.querySelectorAll('tr')].find((tr) => tr.textContent?.includes(name))!;

  const buttonOn = (root: ParentNode, label: string) =>
    [...root.querySelectorAll('button')].find((b) => b.textContent?.trim() === label);

  afterEach(() => {
    // A dialog closed mid-test may still be running its exit animation;
    // drop the overlay so it cannot leak into the next test's button search.
    document.querySelector('cdk-overlay-container')?.remove();
  });

  it('shows the column for the Logos admin and nothing for other roles', async () => {
    const { fx } = await renderPage('logos_admin');
    expect(fx.nativeElement.textContent).toContain('License agreement status');
    expect(fx.nativeElement.querySelectorAll('.license-state')).toHaveLength(3);
    fx.destroy();

    const dev = await renderPage('app_developer');
    expect(dev.fx.nativeElement.textContent).not.toContain('License agreement status');
    expect(dev.fx.nativeElement.querySelectorAll('.license-state')).toHaveLength(0);
    dev.fx.destroy();
  });

  it('shows a green check for an accepted license and a red cross otherwise', async () => {
    const { fx } = await renderPage('logos_admin');
    expect(rowOf(fx, 'openai/gpt-5').querySelector('.license-state--open')).toBeTruthy();
    expect(rowOf(fx, 'mistral/mistral-7b').querySelector('.license-state--ok')).toBeTruthy();
    expect(rowOf(fx, 'meta-llama/llama-3.1-8b').querySelector('.license-state--open')).toBeTruthy();
    fx.destroy();
  });

  it('opens the license dialog with the stored text, the checkbox and a disabled Save', async () => {
    const { fx } = await renderPage('logos_admin');
    (rowOf(fx, 'openai/gpt-5').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    expect(document.body.textContent).toContain('Apache License 2.0 — full text');
    const checkbox = document.querySelector('.license-accept input') as HTMLInputElement;
    expect(checkbox).toBeTruthy();
    expect(checkbox.checked).toBe(false);

    const save = buttonOn(document.body, 'Save');
    expect(save).toBeDefined();
    expect(save!.disabled).toBe(true);

    checkbox.click();
    fx.detectChanges();
    expect(save!.disabled).toBe(false);
    fx.destroy();
  });

  it('saves the acceptance from the dialog, closes it and refreshes the list', async () => {
    const { fx, service } = await renderPage('logos_admin');
    (rowOf(fx, 'openai/gpt-5').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    (document.querySelector('.license-accept input') as HTMLInputElement).click();
    fx.detectChanges();
    const listCallsBeforeSave = service.list.mock.calls.length;
    buttonOn(document.body, 'Save')!.click();
    await tick();
    fx.detectChanges();

    expect(service.approveLicense).toHaveBeenCalledWith(11);
    expect(fx.componentInstance.licenseTarget()).toBeNull();
    expect(fx.componentInstance.notice()).toContain('accepted');
    // The reload after the acceptance re-reads the list (once — the acceptance
    // does not re-run the remote recheck).
    expect(service.list.mock.calls.length).toBe(listCallsBeforeSave + 1);
    fx.destroy();
  });

  it('shows the use policy with the license and extends the acceptance wording', async () => {
    const { fx } = await renderPage('logos_admin');
    (rowOf(fx, 'openai/gpt-5').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    expect(document.body.textContent).toContain('Use policy — USE_POLICY.md');
    expect(document.body.textContent).toContain('Community Use Policy — full text');
    // The policy box gets the reduced height budget next to the full-height
    // license box, so the acceptance checkbox stays above the scroll.
    const policyBox = document.querySelector('pre.license-text--policy');
    expect(policyBox?.textContent).toContain('Community Use Policy — full text');
    expect(document.querySelectorAll('pre.license-text--policy').length).toBe(1);
    // Accepting covers both documents, so the wording says so.
    expect(document.querySelector('.license-accept')?.textContent).toContain('and use policy');
    fx.destroy();
  });

  it('points the acceptance wording to the model’s Hugging Face page', async () => {
    const { fx } = await renderPage('logos_admin');
    (rowOf(fx, 'openai/gpt-5').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    const label = document.querySelector('.license-accept') as HTMLElement;
    expect(label.textContent).toContain(
      'The most current and complete version of the license text can be found on Hugging Face.',
    );
    // The Hugging Face mention is the link to the model's own page, opening
    // in a new tab without the opener's access.
    const link = label.querySelector('a') as HTMLAnchorElement;
    expect(link.textContent).toBe('Hugging Face');
    expect(link.href).toBe('https://huggingface.co/openai/gpt-5');
    expect(link.target).toBe('_blank');
    expect(link.rel).toBe('noopener noreferrer');
    fx.destroy();
  });

  it('offers no use policy section when the repository publishes none', async () => {
    const { fx } = await renderPage('logos_admin');
    (rowOf(fx, 'mistral/mistral-7b').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    expect(document.body.textContent).toContain('MIT License');
    expect(document.body.textContent).not.toContain('Use policy');
    expect(document.querySelector('pre.license-text--policy')).toBeNull();
    fx.destroy();
  });

  it('shows the accepted state with its date, no checkbox and no revoke', async () => {
    const { fx } = await renderPage('logos_admin');
    (rowOf(fx, 'mistral/mistral-7b').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    expect(document.body.textContent).toContain('MIT License');
    expect(document.body.textContent).toContain('Accepted on');
    expect(document.querySelector('.license-accept')).toBeNull();
    // The acceptance is final: no revoke control is offered.
    expect(buttonOn(document.body, 'Revoke acceptance')).toBeUndefined();
    expect(buttonOn(document.body, 'Cancel')).toBeDefined();
    fx.destroy();
  });

  it('offers the Hugging Face page for a pending gated row', async () => {
    const { fx } = await renderPage('logos_admin');
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      (rowOf(fx, 'meta-llama/llama-3.1-8b').querySelector('.license-state') as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.textContent).toContain(
        'its license is only readable on Hugging Face after the',
      );

      buttonOn(document.body, 'Go to Hugging Face')!.click();
      fx.detectChanges();
      expect(openSpy).toHaveBeenCalledWith(
        'https://huggingface.co/meta-llama/llama-3.1-8b',
        '_blank',
        'noopener,noreferrer',
      );
      expect(fx.componentInstance.licenseTarget()).toBeNull();
    } finally {
      openSpy.mockRestore();
      fx.destroy();
    }
  });
});

describe('the reference-only license view (acceptance not required)', () => {
  const OPEN_OPEN = makeRequest({
    id: 21,
    name: 'openai/gpt-5',
    is_gated: false,
    license_status: 'available',
  });
  const OPEN_ACCEPTED = makeRequest({
    id: 22,
    name: 'mistral/mistral-7b',
    is_gated: false,
    license_status: 'available',
    license_approved: true,
  });
  const GATED = makeRequest({
    id: 23,
    name: 'meta-llama/llama-3.1-8b',
    is_gated: true,
    license_status: 'pending',
  });

  const LICENSES: Record<number, ModelLicense> = {
    [OPEN_OPEN.id]: makeLicense({
      status: 'available',
      license_id: 'apache-2.0',
      license_text: 'Apache License 2.0 — full text',
      use_policy_file: 'USE_POLICY.md',
      use_policy_text: 'Community Use Policy — full text',
    }),
    [OPEN_ACCEPTED.id]: makeLicense({
      status: 'available',
      license_id: 'mit',
      license_text: 'MIT License',
      approved: true,
      approved_at: '2026-11-10T12:00:00Z',
    }),
    [GATED.id]: makeLicense({
      status: 'pending',
      license_id: null,
      license_text: null,
    }),
  };

  async function renderPage() {
    TestBed.resetTestingModule();
    await TestBed.configureTestingModule({
      imports: [ModelRequests],
      providers: [
        { provide: ModelManagementService, useValue: modelServiceMock() },
        {
          provide: ModelRequestService,
          useValue: {
            // The webservice reports the setting off.
            list: vi.fn().mockResolvedValue(listResponse([OPEN_OPEN, OPEN_ACCEPTED, GATED], false)),
            vote: vi.fn(),
            undoVote: vi.fn(),
            recheckGated: vi.fn().mockResolvedValue(undefined),
            getLicense: vi.fn(async (id: number) => LICENSES[id]),
            approveLicense: vi.fn(),
          },
        },
        {
          provide: AuthService,
          useValue: { currentUser: signal(makeUser([])), role: signal('logos_admin') },
        },
      ],
    }).compileComponents();
    const fx = TestBed.createComponent(ModelRequests);
    fx.detectChanges();
    await new Promise((resolve) => setTimeout(resolve, 0));
    fx.detectChanges();
    return fx;
  }

  const rowOf = (fx: { nativeElement: HTMLElement }, name: string) =>
    [...fx.nativeElement.querySelectorAll('tr')].find((tr) => tr.textContent?.includes(name))!;

  const buttonOn = (root: ParentNode, label: string) =>
    [...root.querySelectorAll('button')].find((b) => b.textContent?.trim() === label);

  afterEach(() => {
    document.querySelector('cdk-overlay-container')?.remove();
  });

  it('renames the column and shows a document control for non-gated models', async () => {
    const fx = await renderPage();
    expect(fx.nativeElement.textContent).toContain('License agreement');
    expect(fx.nativeElement.textContent).not.toContain('License agreement status');

    // Non-gated rows have no accepted/open state — just the agreement to look at.
    expect(rowOf(fx, 'openai/gpt-5').querySelector('.license-state--doc')).toBeTruthy();
    // Even an already-accepted non-gated row shows the document, not the check.
    expect(rowOf(fx, 'mistral/mistral-7b').querySelector('.license-state--doc')).toBeTruthy();
    expect(fx.nativeElement.querySelectorAll('.license-state--ok')).toHaveLength(0);
    // A gated row keeps its handling: the open flag, not a document.
    expect(rowOf(fx, 'meta-llama/llama-3.1-8b').querySelector('.license-state--open')).toBeTruthy();
    expect(rowOf(fx, 'meta-llama/llama-3.1-8b').querySelector('.license-state--doc')).toBeNull();
    fx.destroy();
  });

  it('offers the non-gated license read-only: the text, a close button, no checkbox and no save', async () => {
    const fx = await renderPage();
    (rowOf(fx, 'openai/gpt-5').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    expect(document.body.textContent).toContain('Apache License 2.0 — full text');
    expect(document.body.textContent).toContain('Use policy — USE_POLICY.md');
    expect(document.querySelector('.license-accept')).toBeNull();
    expect(buttonOn(document.body, 'Save')).toBeUndefined();
    expect(buttonOn(document.body, 'Cancel')).toBeUndefined();

    const close = buttonOn(document.body, 'Close');
    expect(close).toBeDefined();
    close!.click();
    fx.detectChanges();
    expect(fx.componentInstance.licenseTarget()).toBeNull();
    fx.destroy();
  });

  it('hides the acceptance date of an earlier acceptance for a non-gated model', async () => {
    const fx = await renderPage();
    (rowOf(fx, 'mistral/mistral-7b').querySelector('.license-state') as HTMLButtonElement).click();
    fx.detectChanges();
    await tick();
    fx.detectChanges();

    expect(document.body.textContent).toContain('MIT License');
    expect(document.body.textContent).not.toContain('Accepted on');
    expect(buttonOn(document.body, 'Close')).toBeDefined();
    fx.destroy();
  });

  it('keeps the gated row on the Hugging Face path', async () => {
    const fx = await renderPage();
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      (rowOf(fx, 'meta-llama/llama-3.1-8b').querySelector('.license-state') as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.textContent).toContain(
        'its license is only readable on Hugging Face after the',
      );
      // The gated dialog keeps its cancel plus the Hugging Face button — no
      // reference-only close in its place.
      expect(buttonOn(document.body, 'Cancel')).toBeDefined();
      expect(buttonOn(document.body, 'Go to Hugging Face')).toBeDefined();
      expect(buttonOn(document.body, 'Close')).toBeUndefined();
      fx.destroy();
    } finally {
      openSpy.mockRestore();
    }
  });
});
