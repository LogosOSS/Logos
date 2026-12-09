import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { TeamModelRequests } from './model-requests';
import {
  ModelRequestService,
  TeamModelLicense,
  TeamModelRequest,
} from '../../../../../core/services/model-request.service';

const TEAM_ID = 2001;

const makeRequest = (overrides: Partial<TeamModelRequest> = {}): TeamModelRequest => ({
  id: 1,
  name: 'openai/gpt-5',
  request_count: 1,
  is_gated: null,
  license_status: 'available',
  license_approved: false,
  admin_license_approved: false,
  ...overrides,
});

const makeLicense = (overrides: Partial<TeamModelLicense> = {}): TeamModelLicense => ({
  status: 'available',
  license_id: 'apache-2.0',
  license_text: 'Apache License 2.0',
  use_policy_file: null,
  use_policy_text: null,
  approved: false,
  approved_at: null,
  admin_approved: false,
  ...overrides,
});

const listResponse = (models: TeamModelRequest[], requireApproval = true) => ({
  models,
  require_admin_license_approval: requireApproval,
});

let listTeamRequests: ReturnType<typeof vi.fn>;
let getTeamLicense: ReturnType<typeof vi.fn>;
let approveTeamLicense: ReturnType<typeof vi.fn>;

/** Flush the microtask queue so an in-flight load settles. */
const tick = () => new Promise((resolve) => setTimeout(resolve, 0));

describe('TeamModelRequests', () => {
  let page: TeamModelRequests;

  beforeEach(async () => {
    listTeamRequests = vi.fn().mockResolvedValue(listResponse([]));
    getTeamLicense = vi.fn().mockResolvedValue(makeLicense());
    approveTeamLicense = vi.fn().mockResolvedValue(
      makeLicense({ approved: true, approved_at: '2026-11-10T12:00:00Z' }),
    );
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ModelRequestService,
          useValue: { listTeamRequests, getTeamLicense, approveTeamLicense },
        },
      ],
    });
    page = TestBed.runInInjectionContext(() => new TeamModelRequests());
    page.teamId = TEAM_ID;
    page.ngOnInit();
    await tick();
  });

  it('loads the team’s requests and reports the deployment setting', async () => {
    listTeamRequests.mockResolvedValue(
      listResponse([makeRequest({ name: 'acme/model', request_count: 2 })], false),
    );
    page = TestBed.runInInjectionContext(() => new TeamModelRequests());
    page.teamId = TEAM_ID;
    page.ngOnInit();
    await tick();

    expect(listTeamRequests).toHaveBeenCalledWith(TEAM_ID);
    expect(page.requests().map((r) => r.name)).toEqual(['acme/model']);
    expect(page.requireAdminApproval()).toBe(false);
    expect(page.loading()).toBe(false);
  });

  it('reports a load failure instead of crashing', async () => {
    listTeamRequests.mockRejectedValue(new Error('down'));
    page = TestBed.runInInjectionContext(() => new TeamModelRequests());
    page.teamId = TEAM_ID;
    page.ngOnInit();
    await tick();

    expect(page.error()).toBe('Could not load the model requests.');
    expect(page.requests()).toEqual([]);
  });

  it('reports the flag title per license state', () => {
    expect(page.licenseFlagTitle(makeRequest({ license_approved: true }))).toBe(
      'License agreement accepted',
    );
    expect(page.licenseFlagTitle(makeRequest({ is_gated: true }))).toBe(
      'The model is gated — the Logos admin handles access and its license',
    );
    expect(page.licenseFlagTitle(makeRequest())).toBe("Awaiting the Logos admin's acceptance");
    page.requireAdminApproval.set(false);
    expect(page.licenseFlagTitle(makeRequest())).toBe('License agreement not accepted yet');
    expect(
      page.licenseFlagTitle(makeRequest({ license_status: 'no_license' })),
    ).toBe('No license information found on Hugging Face');
    expect(
      page.licenseFlagTitle(makeRequest({ license_status: 'pending' })),
    ).toBe('The license has not been fetched yet');
  });
});

describe('the license agreement column', () => {
  const APPROVED = makeRequest({ id: 21, name: 'acme/accepted', license_approved: true });
  const GATED = makeRequest({ id: 22, name: 'acme/gated', is_gated: true });
  const WAITING = makeRequest({ id: 23, name: 'acme/waiting', is_gated: false });
  const OPEN = makeRequest({ id: 24, name: 'acme/open', is_gated: false, admin_license_approved: true });

  /** A rendered page; `requireApproval` switches the deployment setting. */
  async function renderPage(requireApproval: boolean) {
    TestBed.resetTestingModule();
    listTeamRequests = vi.fn().mockResolvedValue(listResponse([APPROVED, GATED, WAITING, OPEN], requireApproval));
    // The license answer follows the row it is opened for: the open row already
    // has the Logos admin's acceptance, the waiting one does not.
    getTeamLicense = vi.fn().mockImplementation((_teamId: number, modelId: number) =>
      Promise.resolve(makeLicense({ admin_approved: modelId === OPEN.id })));
    approveTeamLicense = vi.fn().mockResolvedValue(
      makeLicense({ approved: true, approved_at: '2026-11-10T12:00:00Z' }),
    );
    await TestBed.configureTestingModule({
      imports: [TeamModelRequests],
      providers: [
        {
          provide: ModelRequestService,
          useValue: { listTeamRequests, getTeamLicense, approveTeamLicense },
        },
      ],
    }).compileComponents();
    const fx = TestBed.createComponent(TeamModelRequests);
    fx.componentInstance.teamId = TEAM_ID;
    fx.detectChanges();
    await tick();
    fx.detectChanges();
    return fx;
  }

  afterEach(() => {
    document.querySelector('cdk-overlay-container')?.remove();
  });

  it('shows one state per row: accepted, gated, waiting and open', async () => {
    const fx = await renderPage(true);
    try {
      const states = [...fx.nativeElement.querySelectorAll('.license-state')] as HTMLButtonElement[];
      expect(states.map((s) => s.className)).toEqual([
        'license-state license-state--ok',
        'license-state license-state--gated',
        'license-state license-state--waiting',
        'license-state license-state--open',
      ]);
      expect(states[2].title).toBe("Awaiting the Logos admin's acceptance");
    } finally {
      fx.destroy();
    }
  });

  it('makes the waiting state disappear once the setting no longer requires the admin', async () => {
    const fx = await renderPage(false);
    try {
      const states = [...fx.nativeElement.querySelectorAll('.license-state')] as HTMLButtonElement[];
      expect(states.map((s) => s.className)).toEqual([
        'license-state license-state--ok',
        'license-state license-state--gated',
        'license-state license-state--open',
        'license-state license-state--open',
      ]);
    } finally {
      fx.destroy();
    }
  });

  it('opens the acceptance dialog for an open row: checkbox, texts and Save', async () => {
    const fx = await renderPage(true);
    try {
      const open = fx.nativeElement.querySelectorAll('.license-state')[3];
      (open as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.textContent).toContain('Apache License 2.0');
      const checkbox = document.body.querySelector('.license-accept input[type="checkbox"]');
      expect(checkbox).not.toBeNull();
      const save = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Save',
      );
      expect(save).toBeDefined();
      // The box is a "not yet" while unchecked.
      expect(save!.disabled).toBe(true);

      (checkbox as HTMLInputElement).click();
      fx.detectChanges();
      expect(save!.disabled).toBe(false);
    } finally {
      fx.destroy();
    }
  });

  it('records the team’s acceptance and updates the row after Save', async () => {
    const fx = await renderPage(true);
    try {
      // The dialog’s Save answers with the license; the list reload picks up the tick.
      listTeamRequests.mockResolvedValue(
        listResponse([APPROVED, GATED, WAITING, makeRequest({ ...OPEN, license_approved: true })], true),
      );
      const open = fx.nativeElement.querySelectorAll('.license-state')[3];
      (open as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      (document.body.querySelector('.license-accept input[type="checkbox"]') as HTMLInputElement).click();
      fx.detectChanges();
      const save = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Save',
      );
      save!.click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(approveTeamLicense).toHaveBeenCalledWith(TEAM_ID, OPEN.id);
      expect(fx.componentInstance.requests()[3].license_approved).toBe(true);
    } finally {
      fx.destroy();
    }
  });

  it('shows the waiting dialog read-only: texts and a note, no checkbox, Close only', async () => {
    const fx = await renderPage(true);
    try {
      getTeamLicense.mockResolvedValue(
        makeLicense({
          license_text: 'Apache License 2.0',
          use_policy_file: 'USE_POLICY.md',
          use_policy_text: 'Use policy of acme/waiting',
        }),
      );
      const waiting = fx.nativeElement.querySelectorAll('.license-state')[2];
      (waiting as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.textContent).toContain('Apache License 2.0');
      expect(document.body.textContent).toContain('Use policy of acme/waiting');
      expect(document.body.textContent).toContain(
        "The Logos admin's acceptance of this license is still pending",
      );
      expect(document.body.querySelector('.license-accept input[type="checkbox"]')).toBeNull();
      const save = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Save',
      );
      expect(save).toBeUndefined();

      const close = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Close',
      );
      close!.click();
      fx.detectChanges();
      expect(fx.componentInstance.licenseTarget()).toBeNull();
    } finally {
      fx.destroy();
    }
  });

  it('unlocks the dialog when the global acceptance arrives after the list loaded', async () => {
    const fx = await renderPage(true);
    try {
      // The list row still reports the waiting state, but the freshly loaded
      // license shows the Logos admin accepted in the meantime, so the dialog
      // must offer the acceptance instead of staying read-only.
      getTeamLicense.mockResolvedValue(makeLicense({ admin_approved: true }));
      const waiting = fx.nativeElement.querySelectorAll('.license-state')[2];
      (waiting as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.querySelector('.license-accept input[type="checkbox"]')).not.toBeNull();
      const save = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Save',
      );
      expect(save).toBeDefined();
    } finally {
      fx.destroy();
    }
  });

  it('shows the gated dialog as information only: no checkbox, Close only', async () => {
    const fx = await renderPage(true);
    try {
      getTeamLicense.mockResolvedValue(
        makeLicense({ status: 'pending', license_id: null, license_text: null }),
      );
      const gated = fx.nativeElement.querySelectorAll('.license-state')[1];
      (gated as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.textContent).toContain('handled by the Logos admin');
      expect(document.body.querySelector('.license-accept input[type="checkbox"]')).toBeNull();
      const close = [...document.body.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Close',
      );
      expect(close).toBeDefined();
    } finally {
      fx.destroy();
    }
  });

  it('shows the accepted state in the dialog: date, no checkbox', async () => {
    const fx = await renderPage(true);
    try {
      getTeamLicense.mockResolvedValue(
        makeLicense({ approved: true, approved_at: '2026-11-10T12:00:00Z' }),
      );
      const accepted = fx.nativeElement.querySelectorAll('.license-state')[0];
      (accepted as HTMLButtonElement).click();
      fx.detectChanges();
      await tick();
      fx.detectChanges();

      expect(document.body.textContent).toContain('Accepted on');
      expect(document.body.querySelector('.license-accept input[type="checkbox"]')).toBeNull();
    } finally {
      fx.destroy();
    }
  });
});

describe('the empty and failed states', () => {
  async function renderPage(withError: boolean) {
    TestBed.resetTestingModule();
    const loader = withError
      ? vi.fn().mockRejectedValue(new Error('down'))
      : vi.fn().mockResolvedValue(listResponse([]));
    await TestBed.configureTestingModule({
      imports: [TeamModelRequests],
      providers: [
        {
          provide: ModelRequestService,
          useValue: {
            listTeamRequests: loader,
            getTeamLicense: vi.fn(),
            approveTeamLicense: vi.fn(),
          },
        },
      ],
    }).compileComponents();
    const fx = TestBed.createComponent(TeamModelRequests);
    fx.componentInstance.teamId = TEAM_ID;
    fx.detectChanges();
    await tick();
    fx.detectChanges();
    return fx;
  }

  afterEach(() => {
    document.querySelector('cdk-overlay-container')?.remove();
  });

  it('offers the empty state when the team asked for no models', async () => {
    const fx = await renderPage(false);
    try {
      expect(fx.nativeElement.textContent).toContain(
        'This team has not requested any models yet.',
      );
    } finally {
      fx.destroy();
    }
  });

  it('offers the error state when the list cannot load', async () => {
    const fx = await renderPage(true);
    try {
      expect(fx.nativeElement.textContent).toContain('Could not load the model requests.');
    } finally {
      fx.destroy();
    }
  });
});
