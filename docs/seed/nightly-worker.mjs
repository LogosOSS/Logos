// Documentation telemetry only. Use the isolated screenshots stack and seed.
// Requires Node.js 22+. No inference or worker-control command is executed.
// It reports its runtime and accepts checks and pushes of node configuration and settings.
const origin = 'http://localhost:19080';
const models = ['llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'];
const accepted = new Set(['validate_node_config', 'sync_node_config', 'sync_node_settings']);
const response = await fetch(`${origin}/logosdb/providers/logosnode/auth`, {
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({
    shared_key: 'docs-role-screenshots-worker',
    capabilities_models: models,
    configured_models: models,
  }),
});
if (!response.ok) throw new Error(`Worker authentication failed: ${response.status}`);
const { session_token } = await response.json();
// The orchestrator issues URL-safe base64 session tokens; anything else is refused
// so the response can only ever fill the token parameter of the fixed endpoint.
if (typeof session_token !== 'string' || !/^[A-Za-z0-9_-]+$/.test(session_token)) {
  throw new Error('Worker authentication returned an invalid session token');
}
const sessionUrl = new URL('/logosdb/providers/logosnode/session', origin.replace('http:', 'ws:'));
sessionUrl.searchParams.set('token', session_token);
const ws = new WebSocket(sessionUrl);
let timer;
function runtimeStatus() {
  return {
    timestamp: new Date().toISOString(),
    supports_benchmark_restart: true,
    supports_nightly_gpu_budget: true,
    devices: {
      nvidia_smi_available: true,
      devices: [{ kind: 'nvidia', name: 'Documentation GPU', memory_total_mb: 46080 }],
    },
    lanes: models.map((model, index) => ({
      lane_id: `docs-lane-${index}`, model, backend: 'vllm', runtime_state: 'running', sleep_state: 'awake', loaded: true, sleeping: false,
      // Deliberately differs from the last benchmark's 20 sequences.
      lane_config: {
        vllm: true,
        vllm_config: {
          ...(index === 0 ? { tensor_parallel_size: 1, kv_cache_memory_bytes: '4G', max_model_len: 32768 } : {}),
          max_num_seqs: 24, max_num_batched_tokens: 8192, enable_prefix_caching: false,
        },
      },
      backend_metrics: { resolved_kv_cache_dtype: 'bfloat16' },
      launch_settings: {
        kv_cache_dtype: 'auto',
        speculative_config: JSON.stringify({ method: 'ngram', num_speculative_tokens: 3, prompt_lookup_min: 2, prompt_lookup_max: 5 }),
      },
    })),
  };
}
ws.addEventListener('open', () => {
  const sendStatus = () => ws.send(JSON.stringify({ type: 'status', runtime: runtimeStatus() }));
  ws.send(JSON.stringify({
    type: 'hello', worker_id: 'Docs Local Worker', capabilities_models: models, configured_models: models,
    actions: ['get_runtime', ...accepted],
  }));
  sendStatus();
  timer = setInterval(sendStatus, 5000);
  console.log('Documentation worker connected. Stop with Ctrl+C after capture.');
});
ws.addEventListener('message', ({ data }) => {
  const message = JSON.parse(data);
  if (message.type !== 'command') return;
  if (message.action === 'get_runtime') {
    ws.send(JSON.stringify({ type: 'command_result', cmd_id: message.cmd_id, success: true, result: runtimeStatus() }));
    return;
  }
  const reply = accepted.has(message.action)
    ? { success: true, result: { ok: true, applied: false, errors: [] } }
    : { success: false, error: 'Documentation worker: commands are disabled' };
  ws.send(JSON.stringify({ type: 'command_result', cmd_id: message.cmd_id, ...reply }));
});
ws.addEventListener('error', () => { throw new Error('Documentation worker connection failed'); });
ws.addEventListener('close', () => { clearInterval(timer); });
process.on('SIGINT', () => { clearInterval(timer); ws.close(); });
