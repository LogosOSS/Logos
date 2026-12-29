import { ComponentFixture, TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap, provideRouter } from '@angular/router';
import { BehaviorSubject } from 'rxjs';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import { ProviderManagementService } from '../../../core/services/provider-management.service';
import { NodeSettings } from '../../../shared/models/node-config.model';
import { NodeSettingsPage } from './node-settings';

const stored = (settings: NodeSettings['settings'] = {}, revision = 2): NodeSettings => ({
  provider_id: 4,
  revision,
  yaml_imported: true,
  settings,
});

describe('NodeSettingsPage', () => {
  let fixture: ComponentFixture<NodeSettingsPage>;
  let service: Record<string, ReturnType<typeof vi.fn>>;

  const settle = async (): Promise<void> => {
    await fixture.whenStable();
    await new Promise((resolve) => setTimeout(resolve, 0));
    fixture.detectChanges();
  };

  const create = async (id = '4'): Promise<HTMLElement> => {
    TestBed.configureTestingModule({
      imports: [NodeSettingsPage],
      providers: [
        provideRouter([]),
        { provide: ProviderManagementService, useValue: service },
        { provide: ActivatedRoute, useValue: { paramMap: new BehaviorSubject(convertToParamMap({ providerId: id })) } },
      ],
    });
    fixture = TestBed.createComponent(NodeSettingsPage);
    fixture.detectChanges();
    await settle();
    return fixture.nativeElement as HTMLElement;
  };

  const page = (): NodeSettingsPage => fixture.componentInstance;
  const poolAction = (root: HTMLElement, label: string): HTMLButtonElement =>
    Array.from(root.querySelectorAll<HTMLButtonElement>('.pool-actions button')).find((b) => b.textContent?.includes(label))!;
  const saveButton = (root: HTMLElement): HTMLButtonElement => root.querySelector('.savebar .btn-primary') as HTMLButtonElement;

  beforeEach(() => {
    TestBed.resetTestingModule();
    service = {
      getNodeSettings: vi.fn().mockResolvedValue(stored({ gpu_devices: 'all' })),
      getNodeInsights: vi.fn().mockResolvedValue({
        provider_id: 4,
        worker: { online: true, calibrating: false, supports_actions: {}, config_revision: 1 },
        gpus: [
          { index: 0, name: 'A100', total_mb: 40000, used_mb: 1 },
          { index: 1, name: 'A100', total_mb: 40000, used_mb: 1 },
        ],
        models: [],
      }),
      getProviders: vi.fn().mockResolvedValue([{ id: 4, name: 'hochbruegge' }]),
      replaceNodeSettings: vi.fn().mockResolvedValue({ provider_id: 4, settings_revision: 3, applied: true, restart_needed: [] }),
    };
  });

  it('shows the stored settings of the node', async () => {
    const root = await create();

    expect(root.querySelector('h1')?.textContent).toContain('hochbruegge');
    expect(root.textContent).toContain('Settings for the whole node');
    expect(poolAction(root, 'Select all').disabled).toBe(true);
    expect(root.textContent).toContain('2 × 39 GB');
    expect(root.querySelectorAll('.gpu--on').length).toBe(2);
    expect(root.textContent).toContain('No changes.');
    expect(saveButton(root).disabled).toBe(true);
  });

  it('says so when the settings cannot be loaded and tries again', async () => {
    service['getNodeSettings'].mockRejectedValueOnce({ error: { error: 'Provider 4 not found' } });
    const root = await create();

    expect(root.textContent).toContain('Provider 4 not found');
    (root.querySelector('.retry') as HTMLButtonElement).click();
    await settle();

    expect(root.querySelector('.pool-actions')).not.toBeNull();
  });

  it('needs a node', async () => {
    const root = await create('x');

    expect(root.textContent).toContain('needs a node');
  });

  it('warns that the worker is offline but still lets the admin save', async () => {
    service['getNodeInsights'].mockResolvedValue({
      provider_id: 4,
      worker: { online: false, calibrating: false, supports_actions: {}, config_revision: 1 },
      gpus: [],
      models: [],
    });
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();

    expect(root.textContent).toContain('Worker offline');
    expect(saveButton(root).disabled).toBe(false);
  });

  it('drops and adds single GPUs, and says all or none when that is what is left', async () => {
    const root = await create();

    page().toggleGpu(1);
    fixture.detectChanges();
    expect(root.querySelectorAll('.gpu').length).toBe(2);
    expect(root.querySelectorAll('.gpu--on').length).toBe(1);
    expect(root.textContent).toContain('GPU pool: all → 0');

    page().toggleGpu(1);
    fixture.detectChanges();
    expect(page().draft()!.gpuMode).toBe('all');
    expect(page().dirty()).toBe(false);

    page().toggleGpu(0);
    page().toggleGpu(1);
    fixture.detectChanges();
    expect(page().draft()!.gpuMode).toBe('none');
    expect(root.textContent).toContain('GPU pool: all → none');
    expect(saveButton(root).disabled).toBe(false);
  });

  it('sets the pool with Select all and Select none; an unset pool reads as all', async () => {
    service['getNodeSettings']!.mockResolvedValue(stored({}));
    const root = await create();

    expect(page().draft()!.gpuMode).toBe('default');
    expect(poolAction(root, 'Select all').disabled).toBe(true);
    expect(root.querySelectorAll('.gpu--on').length).toBe(2);

    poolAction(root, 'Select none').click();
    fixture.detectChanges();
    expect(page().draft()!.gpuMode).toBe('none');
    expect(poolAction(root, 'Select none').disabled).toBe(true);
    expect(root.querySelectorAll('.gpu--on').length).toBe(0);

    poolAction(root, 'Select all').click();
    fixture.detectChanges();
    expect(page().draft()!.gpuMode).toBe('all');
    expect(root.querySelectorAll('.gpu--on').length).toBe(2);
  });

  it('blocks Save with a message at the field while a value cannot be right', async () => {
    const root = await create();

    page().setPoll('0');
    page().setArgs('stray');
    fixture.detectChanges();

    expect(root.textContent).toContain('whole seconds');
    expect(root.textContent).toContain('starts with -');
    expect(saveButton(root).disabled).toBe(true);
  });

  it('saves at the revision it read, reloads and says the worker applies it', async () => {
    service['getNodeSettings'].mockResolvedValueOnce(stored({ gpu_devices: 'all' })).mockResolvedValueOnce(
      stored({ gpu_devices: 'all', gpu_poll_interval: 9 }, 3),
    );
    const root = await create();
    page().setPoll('9');
    page().setReboot('false');
    fixture.detectChanges();

    saveButton(root).click();
    await settle();

    expect(service['replaceNodeSettings']).toHaveBeenCalledWith(4, 2, {
      gpu_devices: 'all',
      auto_reboot_on_stuck_gpu: false,
      gpu_poll_interval: 9,
    });
    expect(root.textContent).toContain('Saved');
    expect(root.textContent).toContain('applies the settings now');
    expect(root.textContent).not.toContain('measured again');
    expect(page().stored()?.revision).toBe(3);
    expect(page().dirty()).toBe(false);
  });

  it('shows the reboot as On until it is set to Off', async () => {
    const root = await create();
    const on = (): string => root.querySelector('#reboot-label')?.closest('.row')?.querySelector('.seg--on')?.textContent?.trim() ?? '';

    expect(on()).toBe('On');
    expect(page().dirty()).toBe(false);

    const row = root.querySelector('#reboot-label')!.closest('.row')!;
    const off = Array.from(row.querySelectorAll<HTMLButtonElement>('.seg button')).find((b) => b.textContent?.trim() === 'Off')!;
    off.click();
    fixture.detectChanges();

    expect(on()).toBe('Off');
    expect(page().draft()!.reboot).toBe('false');
    expect(page().dirty()).toBe(true);

    const onButton = Array.from(row.querySelectorAll<HTMLButtonElement>('.seg button')).find((b) => b.textContent?.trim() === 'On')!;
    onButton.click();
    fixture.detectChanges();

    expect(on()).toBe('On');
    expect(page().draft()!.reboot).toBe('');
    expect(page().dirty()).toBe(false);
  });

  it('says which settings wait for a restart, a running calibration or a connecting worker', async () => {
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();
    service['replaceNodeSettings'].mockResolvedValueOnce({
      provider_id: 4,
      settings_revision: 3,
      applied: true,
      restart_needed: ['gpu_poll_interval'],
    });
    saveButton(root).click();
    await settle();
    expect(root.textContent).toContain('gpu_poll_interval take effect at the next start');

    page().setPoll('10');
    fixture.detectChanges();
    service['replaceNodeSettings'].mockResolvedValueOnce({ provider_id: 4, settings_revision: 4, deferred: true });
    saveButton(root).click();
    await settle();
    expect(root.textContent).toContain('when its running calibration ends');

    page().setPoll('11');
    fixture.detectChanges();
    service['replaceNodeSettings'].mockResolvedValueOnce({ provider_id: 4, settings_revision: 5, applied: false });
    saveButton(root).click();
    await settle();
    expect(root.textContent).toContain('when it connects');
  });

  it('keeps the newer settings when an older request answers last', async () => {
    await create();
    let slow: (value: unknown) => void = () => undefined;
    service['getNodeSettings'].mockReturnValueOnce(new Promise((resolve) => (slow = resolve)));
    const first = page().load();
    service['getNodeSettings'].mockResolvedValueOnce(stored({ gpu_devices: 'none' }, 9));
    await page().load();

    slow(stored({ gpu_devices: '0' }, 5));
    await first;

    expect(page().stored()?.revision).toBe(9);
    expect(page().loading()).toBe(false);
  });

  it('announces the new calibration when the global arguments change', async () => {
    const root = await create();
    page().setArgs('--safetensors-load-strategy=prefetch');
    fixture.detectChanges();
    expect(root.textContent).toContain('every calibration of this node is measured again');

    saveButton(root).click();
    await settle();

    expect(root.textContent).toContain('measured again in the next calibration window');
  });

  it('shows the worker refusal at the field', async () => {
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();
    service['replaceNodeSettings'].mockRejectedValue({
      status: 400,
      error: { error: 'gpu_poll_interval: nope', errors: [{ key: 'gpu_poll_interval', message: 'nope' }] },
    });

    saveButton(root).click();
    await settle();

    expect(root.textContent).toContain('Settings rejected');
    expect(root.textContent).toContain('nope');
    expect(page().fieldError('gpu_poll_interval')).toBe('nope');
  });

  it('shows an engine flag at its default and stores it only when it differs', async () => {
    const root = await create();
    const row = (key: string): Element => root.querySelector(`#${key}-label`)!.closest('.row')!;
    const click = (key: string, text: string): void => {
      Array.from(row(key).querySelectorAll<HTMLButtonElement>('.seg button')).find((b) => b.textContent?.trim() === text)!.click();
      fixture.detectChanges();
    };
    const on = (key: string): string => row(key).querySelector('.seg--on')?.textContent?.trim() ?? '';

    expect(on('sharded_checkpoint_enabled')).toBe('On');
    expect(on('disable_sleep_mode')).toBe('Off');
    click('disable_sleep_mode', 'On');
    expect(on('disable_sleep_mode')).toBe('On');
    expect(page().draft()!.engine['disable_sleep_mode']).toBe('true');
    expect(page().remeasuring()).toBe(true);
    click('disable_sleep_mode', 'Off');
    expect(page().draft()!.engine['disable_sleep_mode']).toBe('');
    expect(page().dirty()).toBe(false);
    click('sharded_checkpoint_enabled', 'Off');
    expect(page().draft()!.engine['sharded_checkpoint_enabled']).toBe('false');
    expect(page().remeasuring()).toBe(false);
  });

  it('shows the Metal settings only for a Metal worker', async () => {
    const heading = (root: HTMLElement): boolean => !!root.querySelector('#engine-metal');
    const cuda = await create();
    expect(heading(cuda)).toBe(false);
    for (const shown of ['#engine-diagnostics', '#reboot-label', '#pool-title']) expect(cuda.querySelector(shown)).not.toBeNull();
    expect(page().platform()).toBeNull();

    TestBed.resetTestingModule();
    service['getNodeInsights'].mockResolvedValue({
      provider_id: 4,
      worker: { online: true, calibrating: false, supports_actions: {}, config_revision: 1, platform: 'metal' },
      gpus: [],
      models: [],
    });
    const root = await create();

    expect(heading(root)).toBe(true);
    expect(root.querySelector('#memory_fraction')).not.toBeNull();
    for (const hidden of ['#engine-diagnostics', '#reboot-label', '#pool-title']) expect(root.querySelector(hidden)).toBeNull();
    const text = root.textContent ?? '';
    for (const key of ['nccl_p2p_available', 'disable_sleep_mode', 'sharded_checkpoint_enabled', 'auto_reboot_on_stuck_gpu', 'gpu_devices']) {
      expect(text).not.toContain(key);
    }
    for (const key of ['global_extra_args', 'gpu_poll_interval', 'allowed_media_domains', 'gpu_performance_score']) {
      expect(text).toContain(key);
    }
    page().setEngine('memory_fraction', '0.8');
    fixture.detectChanges();
    expect(page().changes()).toEqual(['Memory share: default → 0.8']);
    expect(page().remeasuring()).toBe(true);
  });

  it('keeps showing the Metal settings of a Metal node that is offline', async () => {
    service['getNodeInsights'].mockResolvedValue({
      provider_id: 4,
      worker: { online: false, calibrating: false, supports_actions: {}, config_revision: 1, platform: 'metal' },
      gpus: [],
      models: [],
    });
    const root = await create();

    expect(root.textContent).toContain('Worker offline');
    expect(root.querySelector('#engine-metal')).not.toBeNull();
    expect(root.querySelector('#engine-diagnostics')).toBeNull();
  });

  it('offers a reload after a conflict', async () => {
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();
    service['replaceNodeSettings'].mockRejectedValue({ status: 409, error: { error: 'Settings changed meanwhile' } });

    saveButton(root).click();
    await settle();
    expect(root.textContent).toContain('This node was saved elsewhere');

    service['getNodeSettings'].mockResolvedValue(stored({ gpu_devices: '0' }, 5));
    (Array.from(root.querySelectorAll('button')).find((b) => b.textContent?.includes('Reload')) as HTMLButtonElement).click();
    await settle();

    expect(page().stored()?.revision).toBe(5);
    expect(page().failure()).toBeNull();
  });

  it('reports an unreachable Logos and another failure', async () => {
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();
    service['replaceNodeSettings'].mockRejectedValueOnce({ status: 503, error: { error: 'down' } });
    saveButton(root).click();
    await settle();
    expect(root.textContent).toContain('Logos not reachable');

    service['replaceNodeSettings'].mockRejectedValueOnce({ status: 500, error: { error: 'broken' } });
    saveButton(root).click();
    await settle();
    expect(root.textContent).toContain('Could not save');
  });

  it('does not save twice while it runs and resets the draft', async () => {
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();
    let finish: (value: unknown) => void = () => undefined;
    service['replaceNodeSettings'].mockReturnValue(new Promise((resolve) => (finish = resolve)));

    saveButton(root).click();
    void page().save();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(service['replaceNodeSettings']).toHaveBeenCalledTimes(1);
    finish({ provider_id: 4, settings_revision: 3 });
    await settle();

    page().setPoll('11');
    page().reset();
    expect(page().dirty()).toBe(false);
  });

  it('does not call a save failed when only the reload afterwards failed', async () => {
    const root = await create();
    page().setPoll('9');
    fixture.detectChanges();
    service['getNodeSettings'].mockRejectedValue({ status: 502 });

    saveButton(root).click();
    await settle();

    expect(page().failure()).toBeNull();
    expect(root.textContent).toContain('Saved');
    expect(page().stored()).toMatchObject({ revision: 3, settings: { gpu_devices: 'all', gpu_poll_interval: 9 } });
    expect(page().dirty()).toBe(false);
  });
});
