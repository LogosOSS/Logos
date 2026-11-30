import { SimpleChange } from '@angular/core';
import { ComponentFixture, TestBed } from '@angular/core/testing';
import { vi } from 'vitest';
import {
  MaintenancePanel,
  benchmarkRow,
  calibrationRow,
  holderRows,
  laneRestoreRow,
  recoveryRow,
} from './maintenance-panel';
import {
  MaintenanceCalibration,
  MaintenanceLaneRestore,
  MaintenanceStatus,
  StatisticsService,
} from '../../services/statistics.service';
import { ModelManagementService } from '../../../../core/services/model-management.service';

const SINCE = '2026-10-22T04:00:00Z';

function calibration(overrides: Partial<MaintenanceCalibration> = {}): MaintenanceCalibration {
  return {
    provider_id: 24,
    provider_name: 'Mac1',
    claim_token: 'claim-1',
    automatic: true,
    confirmed: true,
    since: SINCE,
    age_s: 3600,
    online: true,
    calibrating: true,
    status_supported: true,
    ...overrides,
  };
}

function status(overrides: Partial<MaintenanceStatus> = {}): MaintenanceStatus {
  return { limit: 1, free: false, calibrations: [], benchmarks: [], recoveries: [], ...overrides };
}

const FREE = status({ free: true });

const RECOVERY = {
  model_provider_id: 31, status: 'restoring', provider_id: 3, provider_name: 'gpu-a',
  model_name: 'Qwen', since: SINCE, age_s: 5,
};

function laneRestore(overrides: Partial<MaintenanceLaneRestore> = {}): MaintenanceLaneRestore {
  return {
    provider_id: 5, provider_name: 'gpu-a', lane_id: 'planner-Mellum', model_name: 'Mellum', gpu_devices: '0,1',
    reason: 'calibration', locked: false, sleeping: false, status: 'pending', attempts: 0, last_error: null,
    since: SINCE, age_s: 60, ...overrides,
  };
}

describe('lane restore rows', () => {
  it('says that a lane loads again on its own while nothing has failed', () => {
    const row = laneRestoreRow(laneRestore());
    expect(row.details).toEqual(['Mellum', 'planner-Mellum', 'GPU 0,1', 'Stopped for a calibration',
      'Loads again automatically']);
    expect(row.canRetry).toBe(false);
    expect(row.warning).toBeNull();
  });

  it('shows the error and offers a retry once an attempt failed', () => {
    const row = laneRestoreRow(laneRestore({ attempts: 1, last_error: 'not enough VRAM' }));
    expect(row.details).toContain('Attempt 1 failed, trying again');
    expect(row.warning).toBe('not enough VRAM');
    expect(row.canRetry).toBe(true);
  });

  it('marks a lane that was given up, and a locked lane that is never given up', () => {
    expect(laneRestoreRow(laneRestore({ status: 'failed', attempts: 3 })).details).toContain('Given up');
    const locked = laneRestoreRow(laneRestore({ locked: true, attempts: 2 }));
    expect(locked.details).toContain('Locked: Logos keeps trying');
    expect(locked.details).not.toContain('Given up');
  });

  it('mentions a lane that goes back to sleep and falls back to the provider id', () => {
    const row = laneRestoreRow(laneRestore({ sleeping: true, provider_name: null, reason: 'nightly' }));
    expect(row.details).toContain('Goes back to sleep');
    expect(row.details).toContain('Stopped for nightly');
    expect(row.provider).toBe('Provider 5');
  });

  it('is not a holder of the slot', () => {
    expect(holderRows(status({ free: true, lane_restores: [laneRestore()] }))).toEqual([]);
  });
});

describe('maintenance holder rows', () => {
  it('offers only a stop for a running calibration on a reachable provider', () => {
    const row = calibrationRow(calibration());
    expect(row.label).toBe('Calibrating');
    expect(row.details).toEqual(['Nightly calibration']);
    expect(row.canStop).toBe(true);
    expect(row.releaseOffered).toBe(false);
    expect(row.warning).toBeNull();
  });

  it('offers the release for an offline provider, which cannot be stopped', () => {
    const row = calibrationRow(calibration({ online: false }));
    expect(row.canStop).toBe(false);
    expect(row.releaseOffered).toBe(true);
    expect(row.warning).toContain('offline');
  });

  it('offers the release when the provider cannot report its calibration status', () => {
    const row = calibrationRow(calibration({ status_supported: false, automatic: false }));
    expect(row.canStop).toBe(true);
    expect(row.releaseOffered).toBe(true);
    expect(row.details).toEqual(['Started by an administrator']);
    expect(row.warning).toContain('Update its worker software');
  });

  it('never offers a release for a session without a claim', () => {
    const row = calibrationRow(
      calibration({ claim_token: null, automatic: null, confirmed: null, since: null, online: false }),
    );
    expect(row.releaseOffered).toBe(false);
    expect(row.details).toEqual(['Running without a claim']);
    expect(row.key).toBe('calibration:live:24');
  });

  it('says when an idle provider has not confirmed the end yet', () => {
    expect(calibrationRow(calibration({ calibrating: false })).details).toContain(
      'Waiting for the provider to confirm the end',
    );
    expect(calibrationRow(calibration({ confirmed: false })).details).toContain('Start not confirmed yet');
  });

  it('offers a cancel only while the benchmark job is active', () => {
    const running = benchmarkRow({
      job_id: 7, status: 'running', provider_id: 3, provider_name: 'gpu-a',
      model_name: 'Qwen', nightly: false, since: SINCE, age_s: 60,
    });
    expect(running.label).toBe('Benchmarking');
    expect(running.details).toEqual(['Qwen', 'Running']);
    expect(running.canCancel).toBe(true);
    const cleanup = benchmarkRow({
      job_id: 8, status: null, provider_id: 3, provider_name: null,
      model_name: null, nightly: true, since: SINCE, age_s: 60,
    });
    expect(cleanup.label).toBe('Nightly benchmark');
    expect(cleanup.provider).toBe('Provider 3');
    expect(cleanup.details).toEqual(['Cleaning up']);
    expect(cleanup.canCancel).toBe(false);
  });

  it('offers only the recovery release for a recovery', () => {
    const row = recoveryRow(RECOVERY);
    expect(row.label).toBe('Nightly recovery');
    expect(row.modelProviderId).toBe(31);
    expect(row.canReleaseRecovery).toBe(true);
    expect(row.canStop || row.canCancel || row.releaseOffered).toBe(false);
    expect(calibrationRow(calibration()).canReleaseRecovery).toBe(false);
  });

  it('shows a cancelled benchmark with its model while its cleanup runs', () => {
    const row = benchmarkRow({
      job_id: 9, status: 'failed', provider_id: 3, provider_name: 'gpu-a',
      model_name: 'Qwen', nightly: false, since: SINCE, age_s: 30,
    });
    expect(row.details).toEqual(['Qwen', 'Cleaning up']);
    expect(row.canCancel).toBe(false);
  });

  it('lists every holder, calibrations first, when several share the slot', () => {
    const rows = holderRows(
      status({
        limit: 2,
        calibrations: [calibration(), calibration({ provider_id: 25, provider_name: 'gpu-b', claim_token: 'claim-2' })],
        benchmarks: [{
          job_id: 7, status: 'pending', provider_id: 3, provider_name: 'gpu-a',
          model_name: null, nightly: false, since: null, age_s: null,
        }],
      }),
    );
    expect(rows.map((r) => r.key)).toEqual(['calibration:claim-1', 'calibration:claim-2', 'benchmark:7']);
    expect(holderRows(null)).toEqual([]);
  });
});

describe('MaintenancePanel', () => {
  let fixture: ComponentFixture<MaintenancePanel>;
  let component: MaintenancePanel;
  let getMaintenanceStatus: ReturnType<typeof vi.fn>;
  let stopCalibration: ReturnType<typeof vi.fn>;
  let releaseCalibrationClaim: ReturnType<typeof vi.fn>;
  let cancelBenchmark: ReturnType<typeof vi.fn>;
  let releaseRecovery: ReturnType<typeof vi.fn>;
  let releaseNodeMaintenance: ReturnType<typeof vi.fn>;
  let retryLaneRestore: ReturnType<typeof vi.fn>;
  let dismissLaneRestore: ReturnType<typeof vi.fn>;

  async function render(initial: MaintenanceStatus): Promise<HTMLElement> {
    getMaintenanceStatus.mockResolvedValue(initial);
    fixture = TestBed.createComponent(MaintenancePanel);
    component = fixture.componentInstance;
    component.ngOnChanges({ now: new SimpleChange(undefined, component.now, true) });
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture.nativeElement as HTMLElement;
  }

  function buttons(root: HTMLElement): string[] {
    return Array.from(root.querySelectorAll('.maintenance__btn')).map((b) => b.textContent!.trim());
  }

  beforeEach(async () => {
    getMaintenanceStatus = vi.fn();
    stopCalibration = vi.fn().mockResolvedValue({ was_active: true });
    releaseCalibrationClaim = vi.fn().mockResolvedValue({ released: true, forced: true });
    cancelBenchmark = vi.fn().mockResolvedValue({ job_id: 7, status: 'failed' });
    releaseRecovery = vi.fn().mockResolvedValue({ released: true, forced: false });
    releaseNodeMaintenance = vi.fn().mockResolvedValue({ released: true });
    retryLaneRestore = vi.fn().mockResolvedValue({ retrying: true });
    dismissLaneRestore = vi.fn().mockResolvedValue({ dismissed: true });
    await TestBed.configureTestingModule({
      imports: [MaintenancePanel],
      providers: [
        { provide: StatisticsService, useValue: { getMaintenanceStatus, stopCalibration, releaseCalibrationClaim, releaseRecovery, releaseNodeMaintenance, retryLaneRestore, dismissLaneRestore } },
        { provide: ModelManagementService, useValue: { cancelBenchmark } },
      ],
    }).compileComponents();
  });

  const NODE = {
    provider_id: 24, provider_name: 'worker-a', deployment_id: 'deploy-1', age_s: 120, remaining_s: 1800,
  };

  it('lists lanes to restore beside a free slot', async () => {
    const root = await render({ ...FREE, lane_restores: [laneRestore({ attempts: 1, last_error: 'no room' })] });
    expect(root.querySelector('.maintenance__badge')!.textContent!.trim()).toBe('Free');
    const item = root.querySelector('[data-kind="lane-restore"]')!;
    expect(item.textContent).toContain('gpu-a');
    expect(item.textContent).toContain('no room');
    expect(buttons(root)).toEqual(['Retry now', 'Do not restore']);
  });

  it('shows no lane section when every lane is back', async () => {
    const root = await render({ ...FREE, lane_restores: [] });
    expect(root.querySelector('[data-kind="lane-restore"]')).toBeNull();
  });

  it('retries a lane that did not come back', async () => {
    const root = await render({ ...FREE, lane_restores: [laneRestore({ status: 'failed', attempts: 3 })] });
    (root.querySelector('.maintenance__btn') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(retryLaneRestore).toHaveBeenCalledWith(5, 'planner-Mellum');
    expect(component.notice()!.kind).toBe('success');
  });

  it('reports a refused retry and re-reads when the lane is gone', async () => {
    retryLaneRestore.mockRejectedValue({ status: 404, error: { detail: 'gone' } });
    const root = await render({ ...FREE, lane_restores: [laneRestore({ attempts: 1 })] });
    (root.querySelector('.maintenance__btn') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(component.notice()!.kind).toBe('error');
    expect(getMaintenanceStatus).toHaveBeenCalledTimes(2);
  });

  it('stops restoring a lane after confirmation', async () => {
    await render({ ...FREE, lane_restores: [laneRestore()] });
    component.askDismiss(component.laneRestores()[0]);
    await component.confirmDismiss();
    expect(dismissLaneRestore).toHaveBeenCalledWith(5, 'planner-Mellum');
    expect(component.dismissTarget()).toBeNull();
    expect(component.notice()!.kind).toBe('success');
  });

  it('keeps the dialog open with the reason when dismissing fails', async () => {
    dismissLaneRestore.mockRejectedValue({ status: 404, error: { detail: 'No longer waiting' } });
    await render({ ...FREE, lane_restores: [laneRestore()] });
    component.askDismiss(component.laneRestores()[0]);
    await component.confirmDismiss();
    expect(component.dismissTarget()).not.toBeNull();
    expect(component.dismissError()).toBe('No longer waiting');
  });

  it('shows a node lease even when the calibration slot is free and confirms its release', async () => {
    const root = await render({ ...FREE, node_maintenance: [NODE] });
    expect(root.querySelector('.maintenance__badge')!.textContent!.trim()).toBe('In use');
    expect(root.textContent).toContain('deploy-1');
    expect(buttons(root)).toEqual(['Release node lease']);
    (root.querySelector('.maintenance__btn') as HTMLButtonElement).click();
    expect(releaseNodeMaintenance).not.toHaveBeenCalled();
    expect(component.nodeTarget()?.deploymentId).toBe('deploy-1');
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.confirmNodeRelease();
    expect(releaseNodeMaintenance).toHaveBeenCalledWith(24, 'deploy-1');
    expect(component.nodeTarget()).toBeNull();
    expect(component.rows()).toEqual([]);
  });

  it('keeps a refused node release visible and allows retry', async () => {
    await render({ ...FREE, node_maintenance: [NODE] });
    component.askNodeRelease(component.rows()[0]);
    releaseNodeMaintenance.mockRejectedValue({ status: 409, error: { detail: 'Deployment changed' } });
    await component.confirmNodeRelease();
    expect(component.nodeError()).toBe('Deployment changed');
    expect(component.nodeTarget()).not.toBeNull();
    expect(component.busyKey()).toBeNull();
  });

  it('sends only one node release while the request is pending', async () => {
    await render({ ...FREE, node_maintenance: [NODE] });
    component.askNodeRelease(component.rows()[0]);
    let finish!: (value: { released: boolean }) => void;
    releaseNodeMaintenance.mockReturnValue(new Promise((resolve) => (finish = resolve)));
    const pending = component.confirmNodeRelease();
    await component.confirmNodeRelease();
    component.closeNodeRelease(false);
    expect(component.nodeTarget()).not.toBeNull();
    expect(releaseNodeMaintenance).toHaveBeenCalledTimes(1);
    finish({ released: true });
    await pending;
  });

  it('says that the slot is free when nothing holds it', async () => {
    const root = await render(FREE);
    expect(root.querySelector('.maintenance__badge')!.textContent!.trim()).toBe('Free');
    expect(root.textContent).toContain('The slot is free.');
    expect(buttons(root)).toEqual([]);
  });

  it('mentions the parallel limit when more than one provider may hold the slot', async () => {
    const root = await render(status({ free: true, limit: 2 }));
    expect(root.textContent).toContain('up to 2 providers at a time');
  });

  it('re-reads the status whenever the page clock moves', async () => {
    await render(FREE);
    component.ngOnChanges({ now: new SimpleChange(1, 2, false) });
    await fixture.whenStable();
    expect(getMaintenanceStatus).toHaveBeenCalledTimes(2);
  });

  it('keeps the last status and shows the error when a read fails', async () => {
    const root = await render(status({ calibrations: [calibration()] }));
    getMaintenanceStatus.mockRejectedValue({ status: 503, error: { error: 'Orchestrator down' } });
    await component.refresh();
    fixture.detectChanges();
    expect(root.textContent).toContain('Could not read the maintenance status: Orchestrator down');
    expect(root.textContent).toContain('Mac1');
  });

  it('stops a calibration and reports the freed slot', async () => {
    const root = await render(status({ calibrations: [calibration()] }));
    expect(buttons(root)).toEqual(['Stop calibration']);
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.stop(component.rows()[0]);
    fixture.detectChanges();
    expect(stopCalibration).toHaveBeenCalledWith(24);
    expect(root.textContent).toContain('Calibration on Mac1 stopped.');
  });

  it('offers the release once a stop leaves the claim in place', async () => {
    const held = status({ calibrations: [calibration()] });
    const root = await render(held);
    getMaintenanceStatus.mockResolvedValue(held);
    await component.stop(component.rows()[0]);
    fixture.detectChanges();
    expect(buttons(root)).toEqual(['Stop calibration', 'Release claim']);
    expect(root.textContent).toContain('release the claim');
  });

  it('offers the release after a failed stop', async () => {
    const root = await render(status({ calibrations: [calibration()] }));
    stopCalibration.mockRejectedValue({ status: 503, error: { error: 'Worker not connected' } });
    await component.stop(component.rows()[0]);
    fixture.detectChanges();
    expect(root.textContent).toContain('Stopping calibration on Mac1 failed: Worker not connected');
    expect(buttons(root)).toContain('Release claim');
  });

  it('releases the claim of an offline provider after confirmation', async () => {
    const root = await render(status({ calibrations: [calibration({ online: false })] }));
    expect(buttons(root)).toEqual(['Release claim']);
    component.askRelease(component.rows()[0]);
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.confirmRelease();
    fixture.detectChanges();
    expect(releaseCalibrationClaim).toHaveBeenCalledWith(24, 'claim-1');
    expect(component.releaseTarget()).toBeNull();
    expect(root.textContent).toContain('released without confirmation from the provider');
  });

  it('keeps the dialog open with the reason when the release is refused', async () => {
    await render(status({ calibrations: [calibration({ online: false })] }));
    releaseCalibrationClaim.mockRejectedValue({ status: 409, error: { detail: 'The worker still reports a calibration session' } });
    component.askRelease(component.rows()[0]);
    await component.confirmRelease();
    expect(component.releaseTarget()).not.toBeNull();
    expect(component.releaseError()).toBe('The worker still reports a calibration session');
  });

  it('cancels a running benchmark through the benchmark service', async () => {
    const root = await render(
      status({
        benchmarks: [{
          job_id: 7, status: 'running', provider_id: 3, provider_name: 'gpu-a',
          model_name: 'Qwen', nightly: false, since: SINCE, age_s: 60,
        }],
      }),
    );
    expect(buttons(root)).toEqual(['Cancel benchmark']);
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.cancel(component.rows()[0]);
    fixture.detectChanges();
    expect(cancelBenchmark).toHaveBeenCalledWith(7);
    expect(root.textContent).toContain('Benchmark on gpu-a cancelled.');
  });

  it('releases a recovery once the worker confirms the original settings', async () => {
    const root = await render(status({ recoveries: [RECOVERY] }));
    expect(buttons(root)).toEqual(['Release recovery']);
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.releaseRecovery(component.rows()[0]);
    fixture.detectChanges();
    expect(releaseRecovery).toHaveBeenCalledWith(31, false);
    expect(root.textContent).toContain('Recovery on gpu-a released.');
    expect(buttons(root)).toEqual([]);
  });

  it('offers Force release only after the normal release is refused', async () => {
    const held = status({ recoveries: [RECOVERY] });
    const root = await render(held);
    releaseRecovery.mockRejectedValue({ status: 409, error: { detail: 'The lane does not run its original settings yet' } });
    getMaintenanceStatus.mockResolvedValue(held);
    await component.releaseRecovery(component.rows()[0]);
    fixture.detectChanges();
    expect(root.textContent).toContain('The lane does not run its original settings yet');
    expect(root.textContent).toContain('force the release');
    expect(buttons(root)).toEqual(['Release recovery', 'Force release']);
    expect(component.forceTarget()).toBeNull();
  });

  it('does not offer Force release for other failures', async () => {
    const root = await render(status({ recoveries: [RECOVERY] }));
    releaseRecovery.mockRejectedValue({ status: 503, error: { error: 'Orchestrator down' } });
    await component.releaseRecovery(component.rows()[0]);
    fixture.detectChanges();
    expect(root.textContent).toContain('Orchestrator down');
    expect(buttons(root)).toEqual(['Release recovery']);
  });

  it('forces the release after confirmation and closes the dialog', async () => {
    const root = await render(status({ recoveries: [RECOVERY] }));
    releaseRecovery.mockRejectedValueOnce({ status: 409, error: { detail: 'The worker is offline' } });
    await component.releaseRecovery(component.rows()[0]);
    component.askForceRelease(component.rows()[0]);
    fixture.detectChanges();
    expect(document.body.textContent).toContain('Check for missing lanes, temporary benchmark lanes and changed settings');
    releaseRecovery.mockResolvedValueOnce({ released: true, forced: true });
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.confirmForceRelease();
    fixture.detectChanges();
    expect(releaseRecovery).toHaveBeenLastCalledWith(31, true);
    expect(component.forceTarget()).toBeNull();
    expect(root.textContent).toContain('released without checking its settings');
  });

  it('keeps the force dialog open with the reason when the forced release fails', async () => {
    await render(status({ recoveries: [RECOVERY] }));
    component.askForceRelease(component.rows()[0]);
    releaseRecovery.mockRejectedValue({ status: 409, error: { detail: 'A recovery is running right now' } });
    await component.confirmForceRelease();
    expect(component.forceTarget()).not.toBeNull();
    expect(component.forceError()).toBe('A recovery is running right now');
  });

  it('ignores a second recovery action while one is in flight', async () => {
    await render(status({ recoveries: [RECOVERY] }));
    let finish!: (v: unknown) => void;
    releaseRecovery.mockReturnValue(new Promise((resolve) => (finish = resolve)));
    const first = component.releaseRecovery(component.rows()[0]);
    await component.releaseRecovery(component.rows()[0]);
    expect(releaseRecovery).toHaveBeenCalledTimes(1);
    finish({ released: true, forced: false });
    await first;
  });

  it('drops the Force release offer once the recovery has left the slot', async () => {
    const held = status({ recoveries: [RECOVERY] });
    const root = await render(held);
    releaseRecovery.mockRejectedValue({ status: 409, error: { detail: 'The worker is offline' } });
    getMaintenanceStatus.mockResolvedValue(held);
    await component.releaseRecovery(component.rows()[0]);
    expect(component.forceOffered().has('recovery:31')).toBe(true);

    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.refresh();
    getMaintenanceStatus.mockResolvedValue(held);
    await component.refresh();
    fixture.detectChanges();
    expect(buttons(root)).toEqual(['Release recovery']);
  });

  it('drops the Release claim offer once the claim has left the slot', async () => {
    const held = status({ calibrations: [calibration()] });
    const root = await render(held);
    stopCalibration.mockRejectedValue({ status: 503, error: { error: 'Worker not connected' } });
    await component.stop(component.rows()[0]);
    getMaintenanceStatus.mockResolvedValue(FREE);
    await component.refresh();
    getMaintenanceStatus.mockResolvedValue(held);
    await component.refresh();
    fixture.detectChanges();
    expect(buttons(root)).toEqual(['Stop calibration']);
  });
});
