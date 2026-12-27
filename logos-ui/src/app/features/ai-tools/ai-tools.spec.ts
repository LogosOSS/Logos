import { ComponentFixture, TestBed } from '@angular/core/testing';

import { MyKeysService } from '../../core/services/my-keys.service';
import { MyKey, ModelAccess } from '../../shared/models/my-key.model';
import {
  AiTools,
  CLAUDE_CODE_CONTEXT_COMFORTABLE,
  CLAUDE_CODE_CONTEXT_FLOOR,
  claudeCodeFitFor,
  servedContextFloorFor,
} from './ai-tools';

const model = (overrides: Partial<ModelAccess> = {}): ModelAccess => ({
  model_name: 'a-model',
  provider_type: 'logosnode',
  context_window_current_min: 262144,
  context_window_current_max: 262144,
  context_window_overall: 262144,
  ...overrides,
});

const KEY: MyKey = {
  id: 1,
  name: 'a key',
  key_value: 'logos-key',
  key_type: 'user',
  environment: 'production',
  log: 'BILLING',
  use_custom_permissions: false,
  used_micro_cents: 0,
  settings: null,
  last_used_at: null,
  rate_limit_usage: null,
  team: {
    id: 1,
    name: 'a team',
    team_monthly_budget_micro_cents: null,
    budget_used_micro_cents: 0,
  },
};

class FakeMyKeysService {
  models: ModelAccess[] = [];

  async getMyKeys(): Promise<MyKey[]> {
    return [KEY];
  }

  async getKeyModels(): Promise<ModelAccess[]> {
    return this.models;
  }
}

describe('the window Claude Code needs', () => {
  it('puts the floor above the reply reservation plus the opening prompt', () => {
    // 13000 opening prompt + 20000 reservation + 3000 hard stop + 1024 headroom.
    expect(CLAUDE_CODE_CONTEXT_FLOOR).toBe(37024);
    // The same, with the 13000-token auto-compact distance instead of the
    // 3000-token hard stop.
    expect(CLAUDE_CODE_CONTEXT_COMFORTABLE).toBe(47024);
  });

  it('rejects the window that produced the report', () => {
    expect(claudeCodeFitFor(model({ context_window_current_min: 32768 }))).toBe('unusable');
  });

  it('accepts a window with room to work', () => {
    // 61440: hard stop at 37212 against a real input cap of 41440, and 27212
    // tokens before auto-compaction — the first window above both thresholds
    // that a worker actually serves.
    expect(claudeCodeFitFor(model({ context_window_current_min: 61440 }))).toBe('ok');
  });

  it('calls a window that starts but compacts at once tight rather than unusable', () => {
    expect(claudeCodeFitFor(model({ context_window_current_min: 40000 }))).toBe('tight');
  });

  it('judges the narrowest reported window, not the widest', () => {
    // The wrapper defaults to "available", but a request may land on any
    // deployment, so the floor is what has to fit.
    const narrowLaneWideModel = model({
      context_window_current_min: 32768,
      context_window_current_max: 32768,
      context_window_overall: 262144,
    });
    expect(servedContextFloorFor(narrowLaneWideModel)).toBe(32768);
    expect(claudeCodeFitFor(narrowLaneWideModel)).toBe('unusable');
  });

  it('never judges a model no lane is serving', () => {
    // Only the profile maximum is known. That is missing information about the
    // window a lane would come up with, not evidence of a narrow one.
    const cold = model({
      context_window_current_min: null,
      context_window_current_max: null,
      context_window_overall: 262144,
    });
    expect(claudeCodeFitFor(cold)).toBe('ok');

    const unknown = model({
      context_window_current_min: null,
      context_window_current_max: null,
      context_window_overall: null,
    });
    expect(claudeCodeFitFor(unknown)).toBe('unknown');
  });
});

describe('AiTools model gating', () => {
  let service: FakeMyKeysService;
  let component: AiTools;

  const build = async (models: ModelAccess[]): Promise<void> => {
    service = new FakeMyKeysService();
    service.models = models;
    await TestBed.configureTestingModule({
      imports: [AiTools],
      providers: [{ provide: MyKeysService, useValue: service }],
    }).compileComponents();
    const fixture = TestBed.createComponent(AiTools);
    component = fixture.componentInstance;
    // ngOnInit pre-selects the key and loads its models; every test starts from
    // the state that leaves behind.
    await component.ngOnInit();
  };

  afterEach(() => TestBed.resetTestingModule());

  it('disables a too-narrow model for Claude Code and says why in the label', async () => {
    await build([model({ model_name: 'narrow', context_window_current_min: 32768 })]);
    component.chooseTool('claudecode');

    // The first option leaves the model unpinned.
    const option = component.modelOptions()[1];
    expect(option.disabled).toBe(true);
    expect(option.label).toContain('32,768');
    expect(option.label).toContain('too small for Claude Code');
  });

  it('leaves the same model selectable for OpenCode', async () => {
    // OpenCode is told what to reserve, so a narrow window costs it reply
    // length rather than the whole session.
    await build([model({ model_name: 'narrow', context_window_current_min: 32768 })]);
    component.chooseTool('opencode');

    expect(component.modelOptions()[0].disabled).toBe(false);
    expect(component.modelUsable()).toBe(true);
  });

  it('blocks Claude Code setup when the key has no accessible models', async () => {
    await build([]);
    component.chooseTool('claudecode');

    expect(component.modelChosen()).toBe(false);
    expect(component.models().length).toBe(0);
    expect(component.ready()).toBe(false);
    expect(component.canOpen(4)).toBe(false);
  });

  it('lets Claude Code continue without a pin when the only model is too narrow', async () => {
    await build([model({ model_name: 'narrow', context_window_current_min: 32768 })]);
    component.chooseTool('claudecode');

    // No auto-pin: the wrapper lists models and the user picks with /model.
    expect(component.modelChosen()).toBe(false);
    expect(component.canOpen(4)).toBe(true);
    expect(component.ready()).toBe(true);
    // Step 3 stays on screen so the blank vs pin choice is explicit.
    expect(component.isSkipped(3)).toBe(false);
  });

  it('blocks install when a too-narrow model is explicitly pinned for Claude Code', async () => {
    await build([model({ model_name: 'narrow', context_window_current_min: 32768 })]);
    component.chooseTool('claudecode');
    component.selectModel('narrow');

    expect(component.modelChosen()).toBe(true);
    expect(component.modelUsable()).toBe(false);
    expect(component.claudeCodeFit()).toBe('unusable');
    expect(component.canOpen(4)).toBe(false);
    expect(component.ready()).toBe(false);
  });

  it('does not auto-pin a model for Claude Code', async () => {
    await build([
      model({ model_name: 'narrow', context_window_current_min: 32768 }),
      model({ model_name: 'wide', context_window_current_min: 131072 }),
    ]);
    component.chooseTool('claudecode');

    expect(component.selected()).toBeNull();
    expect(component.modelChosen()).toBe(false);
    expect(component.canOpen(4)).toBe(true);
    expect(component.ready()).toBe(true);
  });

  it('moves off a blocked model when the tool is switched to Claude Code', async () => {
    await build([
      model({ model_name: 'narrow', context_window_current_min: 32768 }),
      model({ model_name: 'wide', context_window_current_min: 131072 }),
    ]);
    component.chooseTool('opencode');
    component.selectModel('narrow');
    expect(component.modelUsable()).toBe(true);

    component.chooseTool('claudecode');
    expect(component.selected()?.model_name).toBe('wide');
  });

  it('keeps a wide model usable and never skips the Claude Code model step', async () => {
    await build([model({ model_name: 'wide', context_window_current_min: 131072 })]);
    component.chooseTool('claudecode');
    component.selectModel('wide');

    expect(component.modelOptions()[0].value).toBe('');
    expect(component.modelOptions()[1].disabled).toBe(false);
    expect(component.modelOptions()[1].label).toBe('wide');
    expect(component.claudeCodeFit()).toBe('ok');
    expect(component.isSkipped(3)).toBe(false);
  });
});

describe('AiTools key and clipboard actions', () => {
  let service: FakeMyKeysService;
  let component: AiTools;
  let fixture: ComponentFixture<AiTools>;

  beforeEach(async () => {
    service = new FakeMyKeysService();
    await TestBed.configureTestingModule({
      imports: [AiTools],
      providers: [{ provide: MyKeysService, useValue: service }],
    }).compileComponents();
    fixture = TestBed.createComponent(AiTools);
    component = fixture.componentInstance;
    fixture.detectChanges();
    await fixture.whenStable();
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    vi.unstubAllGlobals();
  });

  function clickButton(label: string) {
    const buttons = Array.from(fixture.nativeElement.querySelectorAll('button')) as HTMLButtonElement[];
    const button = buttons.find(b => b.textContent.trim() === label);
    expect(button, label).toBeDefined();
    button!.click();
    fixture.detectChanges();
  }

  it('lists coding tools first and separates product links from primary setup actions', () => {
    const page = fixture.nativeElement as HTMLElement;
    const links = Array.from(page.querySelectorAll<HTMLAnchorElement>('.tool-card h3 a'));
    expect(links.map(link => [link.textContent.trim(), link.href])).toEqual([
      ['Claude Code', 'https://claude.com/claude-code'],
      ['OpenCode', 'https://opencode.ai/'],
      ['OpenClient', 'https://apps.apple.com/app/id6761379499'],
    ]);
    const actions = page.querySelectorAll('.tool-card button.btn-primary');
    expect(Array.from(actions, button => button.textContent?.trim())).toEqual([
      'Choose Claude Code', 'Choose OpenCode', 'Set up OpenClient',
    ]);
  });

  it('opens the chat guide without the coding wizard and copies only the OpenClient URL', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { clipboard: { writeText } });
    const page = fixture.nativeElement as HTMLElement;
    expect(page.querySelector('.stepper')).toBeNull();
    clickButton('Set up OpenClient');
    expect(page.querySelector('.stepper')).toBeNull();
    expect(page.textContent).toContain('logos-search');
    expect(page.textContent).not.toContain(KEY.key_value);
    clickButton('Copy URL');
    await fixture.whenStable();
    expect(writeText).toHaveBeenCalledWith(window.location.origin + '/openai');
    clickButton('All tools');
    clickButton('Choose Claude Code');
    expect(page.querySelector('.chat-guide')).toBeNull();
    expect(page.querySelector('.stepper')).toBeTruthy();
    expect(component.activeTool()).toBe('claudecode');
  });

  it('keeps the OpenCode provider on the versioned API and collapses the private configuration', () => {
    component.models.set([model()]);
    clickButton('Choose OpenCode');
    expect(component.step()).toBe(4);
    clickButton('Continue');
    expect(JSON.parse(component.openCodeConfigJson()).provider.logos.options.baseURL).toBe(window.location.origin + '/v1');
    expect(fixture.nativeElement.querySelector('details').open).toBe(false);
    clickButton('Download config');
    expect(fixture.nativeElement.querySelector('details').open).toBe(false);
  });

  it('loads the models of a key picked by its id', async () => {
    const getKeyModels = vi.spyOn(service, 'getKeyModels');
    component.selectKeyById(String(KEY.id));
    await vi.waitFor(() => expect(getKeyModels).toHaveBeenCalledWith(KEY.id));
    expect(component.selectedKey()).toEqual(KEY);
  });

  it('shows a clipboard error for the command on the selected platform', async () => {
    const writeText = vi.fn().mockRejectedValue(new Error('denied'));
    vi.stubGlobal('navigator', { clipboard: { writeText } });
    component.activeTool.set('claudecode');
    component.step.set(4);
    component.installTab.set('mac');
    fixture.detectChanges();
    const button = fixture.nativeElement.querySelector('.terminal-block button.btn-copy') as HTMLButtonElement;
    button.click();
    await fixture.whenStable();
    expect(writeText).toHaveBeenCalledWith(component.claudeCodeInstallCommands.mac);
    expect(button.textContent).toContain('Copy failed');
  });
});

describe('AiTools shell commands', () => {
  let component: AiTools;
  const hostileName = "模型-💡\nLOGOS\nprintf INJECTED\n'@\n$(whoami); `id` ' \" ‘ ’";
  const hostileKey = "key'\nLOGOS\n'@\n$(whoami)`id`";
  const decode = (encoded: string): string =>
    new TextDecoder().decode(Uint8Array.from(atob(encoded), (char) => char.charCodeAt(0)));
  const payloads = (command: string): string[] =>
    [...command.matchAll(/'([A-Za-z0-9+/]+={0,2})'/g)].map((match) => decode(match[1]));

  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [{ provide: MyKeysService, useValue: new FakeMyKeysService() }],
    });
    component = TestBed.runInInjectionContext(() => new AiTools());
    component.selectedKey.set({ ...KEY, key_value: hostileKey });
    const selected = model({ model_name: hostileName });
    component.selected.set(selected);
    component.models.set([selected, model({ model_name: '__proto__' })]);
  });

  for (const os of ['mac', 'linux', 'windows'] as const) {
    it(`encodes the complete Claude Code configuration for ${os}`, () => {
      component.installTab.set(os);
      const command = component.claudeCodeInstallCommand();
      expect(command).not.toContain(hostileName);
      expect(command).not.toContain(hostileKey);
      expect(command).not.toContain('INJECTED');
      expect(command).not.toContain("<<'LOGOS'");
      expect(command).not.toContain("@'");
      expect(payloads(command)).toContain(
        `LOGOS_URL=${component.baseUrl()}\nLOGOS_MODEL=${hostileName}\nLOGOS_KEY=${hostileKey}\n`,
      );
      if (os === 'windows') {
        expect(command).toContain('[System.Text.Encoding]::UTF8.GetString');
        expect(command).toContain('& $p -Install -LogosConfig $config');
        expect(payloads(command)).toContain(component.wrapperUrl());
      } else {
        expect(command).toContain('| base64 -d');
        expect(command).toContain('| bash ~/.claude-logos-install.sh --install');
      }
    });

    it(`leaves the optional Claude Code model unset for ${os}`, () => {
      component.installTab.set(os);
      component.selected.set(null);
      expect(payloads(component.claudeCodeInstallCommand())).toContain(
        `LOGOS_URL=${component.baseUrl()}\nLOGOS_KEY=${hostileKey}\n`,
      );
    });

    it(`encodes OpenCode model names and credentials for ${os}`, () => {
      component.installTab.set(os);
      const command = component.openCodeMergeCommand();
      expect(command).not.toContain(hostileName);
      expect(command).not.toContain(hostileKey);
      expect(command).not.toContain('INJECTED');
      const config = JSON.parse(payloads(command)[0]);
      const { $schema, ...download } = JSON.parse(component.openCodeConfigJson());
      expect(config).toEqual(download);
      expect(config.model).toBe(`logos/${hostileName}`);
      expect(config.provider.logos.models[hostileName].name).toBe(hostileName);
      expect(config.provider.logos.models['__proto__'].name).toBe('__proto__');
      expect(config.provider.logos.options.apiKey).toBe(hostileKey);
    });
  }

  it('quotes the POSIX download URL as one literal argument', () => {
    const url = "https://example.test/' ; $(whoami) `id`/claude-logos.sh";
    component.wrapperUrl = (() => url) as typeof component.wrapperUrl;
    component.installTab.set('linux');
    expect(component.claudeCodeInstallCommand().split('\n')[0]).toBe(
      "curl -fsSL 'https://example.test/'\\'' ; $(whoami) `id`/claude-logos.sh' -o ~/.claude-logos-install.sh \\",
    );
  });
});
