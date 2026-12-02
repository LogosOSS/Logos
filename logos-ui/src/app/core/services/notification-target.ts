import { AppNotification } from './notification.service';

function identifier(value: unknown): number | null {
  if (typeof value !== 'number') return null;
  return Number.isSafeInteger(value) && value > 0 ? value : null;
}

/** Resolve captured identifiers to an application route, never to a payload-supplied URL. */
export function notificationTarget(item: AppNotification) {
  if (item.type !== 'benchmark_result_ready' || !item.payload || typeof item.payload !== 'object') return null;
  const payload = item.payload as Record<string, unknown>;
  const model = identifier(payload['model_id']);
  const benchmark = identifier('benchmark_id' in payload
    ? payload['benchmark_id'] : payload['best_benchmark_id'] ?? payload['reference_id']);
  if (model === null || benchmark === null) return null;
  return { commands: ['/models', model, 'details'], queryParams: { tab: 'performance', benchmark } };
}


/** A payload model name in the `provider/model` form the vote validation requires. */
function modelName(value: unknown): string | null {
  if (typeof value !== 'string') return null;
  return /^[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+$/.test(value) ? value : null;
}

/**
 * A gated-model notification points at the model's Hugging Face page — the
 * same target as the Model requests page' license dialog. Built from the
 * validated payload value only, never from a payload-supplied URL.
 */
export function notificationExternalUrl(item: AppNotification): string | null {
  if (item.type !== 'gated_model_requested' || !item.payload || typeof item.payload !== 'object') return null;
  const model = modelName((item.payload as Record<string, unknown>)['model']);
  return model === null ? null : `https://huggingface.co/${model}`;
}


/** Older inbox records retain their original body; translate the technical recovery code when rendering. */
export function notificationBody(item: AppNotification): string | null {
  if (item.type !== 'benchmark_result_ready') return item.body;
  return item.body?.replace('Status: interrupted_recovered.', 'Benchmark interrupted; worker configuration recovered.')
    .replace('Status: interrupted_recovery.', 'Benchmark interrupted; worker recovery in progress.') ?? null;
}

/** Short outcomes for final nightly states. Full worker reports stay attached to the record. */
const NIGHTLY_OUTCOMES: Record<string, readonly [string, string]> = {
  interrupted: ['Nightly interrupted', 'Benchmark did not finish'],
  interrupted_recovered: ['Nightly interrupted', 'Worker recovered'],
  interrupted_recovery: ['Nightly interrupted', 'Worker recovery in progress'],
  recovery_required: ['Nightly interrupted', 'Worker recovery needs attention'],
  capacity_deferred: ['Nightly deferred', 'Waiting for GPU capacity'],
  calibration_pending: ['Nightly deferred', 'Waiting for calibration'],
  disabled: ['Nightly stopped', 'Rotation was disabled'],
  cancelled: ['Nightly cancelled', 'Benchmark did not finish'],
  preparation_timeout: ['Nightly stopped', 'Worker preparation timed out'],
  lease_lost: ['Nightly interrupted', 'Maintenance lock lost'],
  stalled: ['Nightly stopped', 'No progress for five minutes'],
};

/** Older nightly records put the configuration count in the first report line. */
function successfulConfigurations(payload: Record<string, unknown>, body: string | null): string | null {
  const saved = body?.split('\n', 1)[0].match(/(?:^| · |: )(\d+) successful configurations?\b/i);
  const count = payload['successful_configurations'] ?? (saved ? Number(saved[1]) : null);
  if (typeof count !== 'number' || !Number.isSafeInteger(count) || count < 0) return null;
  return `${count} successful configuration${count === 1 ? '' : 's'}`;
}

/** A compact inbox preview. The full report remains available in the notification details. */
export function notificationPreview(item: AppNotification) {
  if (item.type !== 'benchmark_result_ready') return { title: item.title, summary: item.body };
  const payload = (item.payload && typeof item.payload === 'object' ? item.payload : {}) as Record<string, unknown>;
  const count = successfulConfigurations(payload, item.body);
  const reportLine = notificationBody(item)?.split('\n').map(line => line.trim())
    .find(line => line && line !== item.title && line !== 'Production settings restored.');
  const fallback = { title: item.title, summary: count ?? reportLine ?? null };
  // Earlier producers recorded either a status code or its label in the saved report.
  const savedStatus = item.body?.match(/\bStatus: ([a-z_]+)\./)?.[1];
  const status = payload['status'] ?? savedStatus
    ?? (/(?:^|\n)Window closed below half\.(?:\s|$)/i.test(item.body ?? '') ? 'window_closed_below_half' : null);
  if (typeof status !== 'string') return fallback;

  const worker = typeof payload['provider_name'] === 'string' ? payload['provider_name'].trim() : '';
  const preview = (title: string, summary: string | null) => ({ title: worker ? `${title} · ${worker}` : title, summary });
  if (status === 'window_closed_below_half') return preview('Nightly window ended', count ?? 'Last run stopped early');
  if (status === 'completed' || status === 'window_closed') {
    const title = status === 'window_closed' ? 'Nightly window ended' : 'Nightly finished';
    const adoption = payload['production_adoption'];
    const adoptedId = adoption && typeof adoption === 'object' && 'benchmark_id' in adoption
      ? identifier(adoption.benchmark_id) : null;
    if (adoptedId) return preview(title, `Adopted settings from #${adoptedId}`);
    if (adoption === null) return preview(title, 'No settings adopted');
    return preview(title, fallback.summary);
  }
  if (status === 'adoption_failed' || status === 'failed') {
    const reason = [payload['reason'], payload['interruption_reason']]
      .find((value): value is string => typeof value === 'string' && value.trim().length > 0);
    const title = status === 'adoption_failed' ? 'Nightly adoption failed' : 'Nightly benchmark failed';
    return preview(title, reason?.trim().split('\n', 1)[0].trim() ?? fallback.summary);
  }
  return Object.hasOwn(NIGHTLY_OUTCOMES, status) ? preview(...NIGHTLY_OUTCOMES[status]) : fallback;
}
