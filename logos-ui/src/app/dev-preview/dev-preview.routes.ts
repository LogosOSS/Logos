// TEMPORARY: a preview of the model page with fixed data. Not to be committed.
import { Routes } from '@angular/router';

import { ProviderManagementService } from '../core/services/provider-management.service';
import { NodeConfig, NodeInsights, NodeModelInsight } from '../shared/models/node-config.model';

const OLD_COMMIT = '1234567890abcdef1234567890abcdef12345678';

const calibrated = (name: string): NodeModelInsight =>
  ({
    model_name: name,
    reported: true,
    row: true,
    source: 'ui',
    configured: true,
    calibration: {
      status: 'calibrated',
      reason: null,
      context_limit: 32768,
      results: [
        {
          tp: 1,
          active: true,
          base_residency_mb: 12000,
          loaded_vram_mb: 12000,
          measured_kv_mb: 4096,
          kv_min_mb: 1024,
          kv_max_mb: 4096,
          pairs: [{ kv_mb: 4096, max_model_len: 32768, measured: true }],
          cold_load_time_s: 54.6,
          wake_from_sleep_time_s: 1.3,
          enforce_eager: true,
        },
      ],
    },
    benchmark: null,
    calibrating: false,
  }) as unknown as NodeModelInsight;

const waiting = (name: string): NodeModelInsight =>
  ({
    ...calibrated(name),
    row: false,
    configured: false,
    model_id: 9,
    calibration: { status: 'unsupported', reason: 'requires-trust-remote-code', results: [] },
  }) as unknown as NodeModelInsight;

// The model name picks the stage:
//   openbmb/MiniCPM-2B-sft-bf16  waits for the approval, the Hub names the commit
//   acme/private-repo            waits for the approval, the Hub cannot say (paste the hash)
//   Qwen/Qwen2.5-0.5B            approved and pinned to an old commit, a newer one exists
const config: NodeConfig = {
  provider_id: 4,
  revision: 3,
  yaml_imported: true,
  entries: [
    {
      model_name: 'Qwen/Qwen2.5-0.5B',
      capability: {},
      overrides: {
        extra_args: ['--trust-remote-code', `--revision=${OLD_COMMIT}`, `--code-revision=${OLD_COMMIT}`],
      },
    },
  ],
};

const insights: NodeInsights = {
  provider_id: 4,
  worker: { online: true, calibrating: false, supports_actions: {}, config_revision: 3 },
  gpus: [],
  models: [waiting('openbmb/MiniCPM-2B-sft-bf16'), waiting('acme/private-repo'), calibrated('Qwen/Qwen2.5-0.5B')],
} as unknown as NodeInsights;

const rejected: Record<string, string> = {};

const mock = {
  getRemoteCodeRejection: async (model: string) => ({ commit: rejected[model] ?? null }),
  rejectRemoteCodeCommit: async (model: string, commit: string) => {
    rejected[model] = commit;
    return { commit };
  },
  getNodeConfig: async () => structuredClone(config),
  getNodeInsights: async () => structuredClone(insights),
  getProviders: async () => [{ id: 4, name: 'preview-worker' }],
  replaceNodeConfig: async (_id: number, _revision: number, entries: NodeConfig['entries']) => {
    config.entries = structuredClone(entries);
    config.revision += 1;
    return { provider_id: 4, config_revision: config.revision };
  },
  calibrateModel: async () => ({ count: 1 }),
  retryCalibration: async () => ({ count: 1 }),
  stopCalibration: async () => ({ count: 1 }),
};

export const devPreviewRoutes: Routes = [
  {
    path: 'dev-preview/:providerId/models',
    providers: [{ provide: ProviderManagementService, useValue: mock }],
    loadComponent: () => import('../features/providers/node-model/node-model').then((m) => m.NodeModel),
  },
];
