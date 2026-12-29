import { Injectable, inject } from '@angular/core';
import { HttpClient } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import {
  Provider,
  ModelConnection,
  AddProviderPayload,
  UpdateProviderPayload,
  ProviderSpendStatus,
  ProviderSpendChange,
} from '../../shared/models/provider.model';
import {
  NodeConfig,
  NodeConfigEntry,
  NodeInsights,
  NodeSettings,
  NodeSettingsSaved,
  NodeSettingsValues,
  NodeShareResult,
  NodeShares,
} from '../../shared/models/node-config.model';

@Injectable({ providedIn: 'root' })
export class ProviderManagementService {
  private http = inject(HttpClient);

  getProviders(): Promise<Provider[]> {
    return firstValueFrom(this.http.post<Provider[]>('/api/logosdb/get_providers', {}));
  }

  setCloudProviderOrder(expectedIds: number[], providerIds: number[]): Promise<void> {
    return firstValueFrom(this.http.put<void>('/api/logosdb/providers/cloud-order', {
      expected_provider_ids: expectedIds,
      provider_ids: providerIds,
    }));
  }

  getMonthlySpendCap(id: number): Promise<ProviderSpendStatus> {
    return firstValueFrom(this.http.get<ProviderSpendStatus>(
      `/api/logosdb/providers/${id}/monthly-spend-cap`,
    ));
  }

  updateMonthlySpendCap(id: number, change: ProviderSpendChange): Promise<ProviderSpendStatus> {
    return firstValueFrom(this.http.put<ProviderSpendStatus>(
      `/api/logosdb/providers/${id}/monthly-spend-cap`, change,
    ));
  }

  addProvider(payload: AddProviderPayload): Promise<any> {
    return firstValueFrom(this.http.post<any>('/api/logosdb/add_provider', {
      provider_name:      payload.name,
      ...(payload.provider_type === 'cloud' ? {
        base_url: payload.base_url ?? null,
        api_key: payload.api_key ?? null,
        auth_name: payload.auth_name ?? null,
        auth_format: payload.auth_format ?? null,
      } : {}),
      provider_type:      payload.provider_type,
      cloud_provider_type: payload.cloud_provider_type ?? null,
      eu_processing_verified: payload.eu_processing_verified,
      reserved:           payload.reserved,
      privacy_level:      payload.privacy_level,
    }));
  }

  updateProvider(payload: UpdateProviderPayload): Promise<any> {
    return firstValueFrom(this.http.post<any>('/api/logosdb/update_provider', {
      provider_id:        payload.provider_id,
      provider_name:      payload.name ?? null,
      ...(payload.provider_type !== 'logosnode' ? {
        base_url: payload.base_url ?? null,
        api_key: payload.api_key,
        auth_name: payload.auth_name,
        auth_format: payload.auth_format,
      } : {}),
      provider_type:      payload.provider_type ?? null,
      cloud_provider_type: payload.cloud_provider_type ?? null,
      eu_processing_verified: payload.eu_processing_verified,
      reserved:           payload.reserved,
      privacy_level:      payload.privacy_level ?? null,
    }));
  }

  rotateWorkerKey(id: number): Promise<{ api_key: string }> {
    return firstValueFrom(this.http.post<{ api_key: string }>(
      `/api/logosdb/providers/${id}/rotate_worker_key`, {},
    ));
  }

  replaceCloudKey(id: number, apiKey: string | null, modelId?: number): Promise<{ api_key_hint: string | null }> {
    return firstValueFrom(this.http.post<{ api_key_hint: string | null }>(
      `/api/logosdb/providers/${id}/replace_cloud_key`,
      apiKey === null ? { clear: true, model_id: modelId } : { api_key: apiKey, model_id: modelId },
    ));
  }

  deleteProvider(id: number): Promise<void> {
    return firstValueFrom(this.http.post<void>('/api/logosdb/delete_provider', { provider_id: id }));
  }

  /**
   * Trigger the orchestrator to re-read every cloud provider's /v1/models
   * listing now. Resolves only once the orchestrator has accepted the
   * refresh (503 when it could not be reached); the sync pass itself runs
   * asynchronously there — see modelSyncStatus() for its completion state.
   */
  refreshModels(): Promise<{ result: string }> {
    return firstValueFrom(this.http.post<{ result: string }>('/api/logosdb/refresh_models', {}));
  }

  /**
   * A cloud model sync's in-flight state: `true` while a pass is running or
   * queued, `false` once the orchestrator explicitly reports none in flight,
   * and `null` when its status could not be read (timeout, rolling deploy).
   * Only an explicit `false` ends the refresh wait — a `null` is unknown,
   * not done.
   */
  modelSyncStatus(): Promise<{ running: boolean | null }> {
    return firstValueFrom(this.http.post<{ running: boolean | null }>('/api/logosdb/model_sync_status', {}));
  }

  /** The stored model list of a logosnode and its revision. */
  getNodeConfig(providerId: number): Promise<NodeConfig> {
    return firstValueFrom(this.http.post<NodeConfig>('/api/logosdb/node_config/get', { provider_id: providerId }));
  }

  /**
   * Replaces the whole list. `expectedRevision` is the revision that was read:
   * another save in between answers 409, a worker that refuses the list 400.
   */
  replaceNodeConfig(
    providerId: number,
    expectedRevision: number,
    entries: NodeConfigEntry[],
  ): Promise<{ provider_id: number; config_revision: number }> {
    return firstValueFrom(
      this.http.post<{ provider_id: number; config_revision: number }>('/api/logosdb/node_config/replace', {
        provider_id: providerId,
        expected_revision: expectedRevision,
        entries,
      }),
    );
  }

  /** The commit an admin declined for a model that runs custom code; null when none was. */
  getRemoteCodeRejection(modelName: string): Promise<{ commit: string | null }> {
    return firstValueFrom(
      this.http.post<{ commit: string | null }>('/api/logosdb/remote_code/rejection', { model_name: modelName }),
    );
  }

  /** Decline a commit: the model is not offered it again, until the repository has a newer one. */
  rejectRemoteCodeCommit(modelName: string, commit: string): Promise<{ commit: string }> {
    return firstValueFrom(
      this.http.post<{ commit: string }>('/api/logosdb/remote_code/reject', { model_name: modelName, commit }),
    );
  }

  /** Measured and benchmarked values next to the models of a logosnode. */
  getNodeInsights(providerId: number): Promise<NodeInsights> {
    return firstValueFrom(this.http.post<NodeInsights>('/api/logosdb/node_config/insights', { provider_id: providerId }));
  }

  /** The nodes of the same platform that share the configuration of a model with this node, or could. */
  getNodeShares(providerId: number, model: string): Promise<NodeShares> {
    return firstValueFrom(this.http.post<NodeShares>('/api/logosdb/node_config/shares', { provider_id: providerId, model }));
  }

  /** Gives the configuration of a model to nodes. The answer has one result for each node. */
  addNodeShares(providerId: number, model: string, targets: number[]): Promise<{ results: NodeShareResult[] }> {
    return firstValueFrom(
      this.http.post<{ results: NodeShareResult[] }>('/api/logosdb/node_config/share_add', { provider_id: providerId, model, targets }),
    );
  }

  /** Removes a node from the sharing. With disconnect, a node that took the configuration also loses its configuration of the model. */
  removeNodeShare(providerId: number, model: string, target: number, disconnect = false): Promise<unknown> {
    return firstValueFrom(
      this.http.post('/api/logosdb/node_config/share_remove', { provider_id: providerId, model, target, disconnect }),
    );
  }

  /** Gives the current configuration of a model to every node that took it before. */
  applyNodeShares(providerId: number, model: string): Promise<{ results: NodeShareResult[] }> {
    return firstValueFrom(
      this.http.post<{ results: NodeShareResult[] }>('/api/logosdb/node_config/share_apply', { provider_id: providerId, model }),
    );
  }

  getNodeSettings(providerId: number): Promise<NodeSettings> {
    return firstValueFrom(this.http.post<NodeSettings>('/api/logosdb/node_settings/get', { provider_id: providerId }));
  }

  /** Saves the whole settings document; expectedRevision is the one the admin read. */
  replaceNodeSettings(
    providerId: number,
    expectedRevision: number,
    settings: NodeSettingsValues,
  ): Promise<NodeSettingsSaved> {
    return firstValueFrom(
      this.http.post<NodeSettingsSaved>('/api/logosdb/node_settings/replace', {
        provider_id: providerId,
        expected_revision: expectedRevision,
        settings,
      }),
    );
  }

  /** Starts a calibration of one model; the worker measures it right away. */
  calibrateModel(providerId: number, model: string): Promise<{ message?: string; count?: number }> {
    return firstValueFrom(
      this.http.post<{ message?: string; count?: number }>('/api/logosdb/providers/logosnode/calibrate_uncalibrated', {
        provider_id: providerId,
        model,
      }),
    );
  }

  /**
   * Drops the verdict "unsupported" of one model and calibrates it again in the same request; the server does both
   * so that the worker's state, which still names the model unsupported for a moment, cannot refuse the start.
   */
  retryCalibration(providerId: number, model: string): Promise<{ message?: string; count?: number; models?: string[] }> {
    return firstValueFrom(
      this.http.post<{ message?: string; count?: number; models?: string[] }>('/api/logosdb/node_config/retry_calibration', {
        provider_id: providerId,
        model,
      }),
    );
  }

  /** Stops the calibration session of the node; the model in progress stays uncalibrated. */
  stopCalibration(providerId: number): Promise<{ message?: string; was_active?: boolean; current_model?: string }> {
    return firstValueFrom(
      this.http.post<{ message?: string; was_active?: boolean; current_model?: string }>(
        '/api/logosdb/providers/logosnode/stop_calibration',
        { provider_id: providerId },
      ),
    );
  }

  /** Restarts a running lane in place from the stored configuration; `restarting` is true while the start goes on. */
  restartLane(providerId: number, laneId: string): Promise<{ restarted?: boolean; restarting?: boolean }> {
    return firstValueFrom(
      this.http.post<{ restarted?: boolean; restarting?: boolean }>('/api/logosdb/providers/logosnode/lanes/restart', {
        provider_id: providerId,
        lane_id: laneId,
      }),
    );
  }

  getProviderModels(providerId: number): Promise<ModelConnection[]> {
    return firstValueFrom(this.http.post<ModelConnection[]>('/api/logosdb/get_provider_models', { provider_id: providerId }));
  }

  connectModel(providerId: number, modelId: number, endpoint?: string, apiKey?: string): Promise<void> {
    return firstValueFrom(this.http.post<void>('/api/logosdb/connect_model_provider', {
      provider_id: providerId,
      model_id:    modelId,
      endpoint:    endpoint ?? null,
      api_key:     apiKey   ?? null,
    }));
  }

  disconnectModel(providerId: number, modelId: number): Promise<void> {
    return firstValueFrom(this.http.post<void>('/api/logosdb/disconnect_model_provider', {
      provider_id: providerId,
      model_id:    modelId,
    }));
  }
}
