//! One live AISim vLLM engine per simulated serving lane. Logos owns placement and lifecycle.
use std::collections::HashMap;
use std::io::{self, BufRead, Write};
use std::num::NonZeroU32;
use std::sync::{Arc, mpsc};
use std::time::{Duration, Instant};

use aisim_core::engine::generalized::{EngineIdentity, SchedulerCommand};
use aisim_core::engine::{
    Command, Engine, EngineConfig, EngineFactory, Output, Request, TimingModel,
};
use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize};
use uuid::Uuid;

#[derive(Deserialize)]
struct Config {
    prefill_tokens_s: f64,
    decode_tokens_s: f64,
    concurrency_slowdown: f64,
    time_factor: f64,
    max_num_seqs: usize,
    max_num_batched_tokens: usize,
    max_model_len: usize,
    block_size: usize,
    num_gpu_blocks: usize,
}

struct ProfileTiming {
    prefill_tokens_s: f64,
    decode_tokens_s: f64,
    concurrency_slowdown: f64,
}

impl ProfileTiming {
    fn milliseconds(&self, tokens_per_sequence: f64, sequences: usize, rate: f64) -> f64 {
        if sequences == 0 {
            return 0.0;
        }
        let slowdown = 1.0 + self.concurrency_slowdown * (sequences - 1) as f64;
        1000.0 * tokens_per_sequence * slowdown / rate
    }
}

impl TimingModel for ProfileTiming {
    fn predict_prefill_ms(
        &self,
        batch: usize,
        mean_input: usize,
        mean_prefix: usize,
    ) -> Result<f64> {
        Ok(self.milliseconds(
            mean_input.saturating_sub(mean_prefix) as f64,
            batch,
            self.prefill_tokens_s,
        ))
    }

    fn predict_prefill_totals_ms(
        &self,
        batch: usize,
        new_tokens: usize,
        _prefix: usize,
    ) -> Result<f64> {
        Ok(self.milliseconds(
            new_tokens as f64 / batch.max(1) as f64,
            batch,
            self.prefill_tokens_s,
        ))
    }

    fn predict_decode_ms(
        &self,
        batch: usize,
        _active_kv: usize,
        _context: usize,
        _total_kv: usize,
    ) -> Result<f64> {
        Ok(self.milliseconds(1.0, batch, self.decode_tokens_s))
    }
}

#[derive(Deserialize)]
#[serde(untagged, deny_unknown_fields)]
enum Input {
    Submit {
        id: u32,
        prompt_tokens: usize,
        output_tokens: usize,
    },
    Cancel {
        cancel: u32,
    },
}

#[derive(Serialize)]
struct Tokens {
    id: u32,
    tokens: usize,
    finished: bool,
    rejected: bool,
}

#[derive(Default)]
struct Stream {
    first_sent: bool,
    buffered: usize,
}

struct Lane {
    engine: Engine,
    streams: HashMap<u32, Stream>,
    max_model_len: usize,
}

impl Lane {
    fn new(cfg: &Config) -> Result<Self> {
        ensure!(
            cfg.time_factor.is_finite() && cfg.time_factor > 0.0,
            "invalid time factor"
        );
        for rate in [cfg.prefill_tokens_s, cfg.decode_tokens_s] {
            ensure!(
                rate.is_finite() && rate > 0.0,
                "invalid calibrated token rate"
            );
        }
        ensure!(
            cfg.concurrency_slowdown.is_finite() && cfg.concurrency_slowdown >= 0.0,
            "invalid concurrency slowdown"
        );
        let timing = Arc::new(ProfileTiming {
            prefill_tokens_s: cfg.prefill_tokens_s,
            decode_tokens_s: cfg.decode_tokens_s,
            concurrency_slowdown: cfg.concurrency_slowdown,
        });
        let config = EngineConfig {
            num_gpu_blocks: cfg.num_gpu_blocks,
            block_size: cfg.block_size,
            max_model_len: Some(cfg.max_model_len),
            max_num_seqs: cfg.max_num_seqs,
            max_num_batched_tokens: cfg.max_num_batched_tokens,
            // The public observations contain lengths. They do not identify reusable prompt prefixes.
            enable_prefix_caching: false,
            ..EngineConfig::default()
        };
        let engine = EngineFactory::with_timing_model(config, timing)?
            .build(EngineIdentity::new(0), NonZeroU32::MIN)?;
        Ok(Self {
            engine,
            streams: HashMap::new(),
            max_model_len: cfg.max_model_len,
        })
    }

    fn accept(&mut self, input: Input, now_ms: f64) -> Result<()> {
        let command = match input {
            Input::Submit {
                id,
                prompt_tokens,
                output_tokens,
            } => {
                ensure!(
                    id > 0 && !self.streams.contains_key(&id),
                    "duplicate or invalid request id"
                );
                ensure!(
                    prompt_tokens > 0 && prompt_tokens <= self.max_model_len && output_tokens > 0,
                    "invalid request lengths"
                );
                self.streams.insert(id, Stream::default());
                Command::Submit(Request {
                    request_id: Uuid::from_u128(u128::from(id)),
                    tokens: vec![id; prompt_tokens],
                    max_output_tokens: output_tokens,
                    output_token_ids: None,
                    session_id: None,
                    images: Vec::new(),
                    kv_hint: None,
                })
            }
            Input::Cancel { cancel } => {
                self.streams.remove(&cancel);
                Command::CancelRequest {
                    request_id: Uuid::from_u128(u128::from(cancel)),
                    discard_pending_output: true,
                }
            }
        };
        self.engine
            .apply_command_effects(SchedulerCommand::new(0, command), now_ms)?;
        Ok(())
    }

    fn deliver(&mut self, output: Output) -> Option<Tokens> {
        let id = output.request_id.as_u128() as u32;
        let stream = self.streams.get_mut(&id)?;
        stream.buffered += usize::from(output.token_id.is_some());
        if !output.completed
            && !output.rejected
            && (stream.first_sent && stream.buffered < 16 || stream.buffered == 0)
        {
            return None;
        }
        let finished = output.completed || output.rejected;
        let tokens = std::mem::take(&mut stream.buffered);
        stream.first_sent = true;
        if finished {
            self.streams.remove(&id);
        }
        Some(Tokens {
            id,
            tokens,
            finished,
            rejected: output.rejected,
        })
    }
}

fn write_line(writer: &mut impl Write, value: &impl Serialize) -> Result<()> {
    serde_json::to_writer(&mut *writer, value)?;
    writeln!(writer)?;
    writer.flush()?;
    Ok(())
}

fn read_inputs(tx: mpsc::Sender<Result<Input>>) {
    for line in io::stdin().lock().lines() {
        let input = line
            .map_err(anyhow::Error::from)
            .and_then(|line| serde_json::from_str(&line).context("invalid lane command"));
        if tx.send(input).is_err() {
            break;
        }
    }
}

fn main() -> Result<()> {
    let mut line = String::new();
    io::stdin().read_line(&mut line)?;
    let config: Config = serde_json::from_str(&line).context("invalid lane configuration")?;
    let mut lane = Lane::new(&config)?;
    let speed = config.time_factor;
    let (tx, rx) = mpsc::channel();
    std::thread::spawn(|| read_inputs(tx));
    let mut writer = io::stdout().lock();
    write_line(
        &mut writer,
        &serde_json::json!({"ready": true, "engine": "aisim-core", "version": "0.14.0"}),
    )?;
    let origin = Instant::now();
    let elapsed_ms = || origin.elapsed().as_secs_f64() * 1000.0 * speed;
    let mut now_ms = elapsed_ms();
    let mut metrics = (0, 0, 0.0);
    loop {
        while let Ok(input) = rx.try_recv() {
            lane.accept(input?, now_ms)?;
        }
        let Some(pass) = lane.engine.execute_pass(now_ms)? else {
            let Ok(input) = rx.recv() else { return Ok(()) };
            now_ms = now_ms.max(elapsed_ms());
            lane.accept(input?, now_ms)?;
            continue;
        };
        // Accept arrivals/cancellations while a forward pass is in flight. Its selected batch completes once.
        loop {
            let remaining = (pass.end_ms - elapsed_ms()) / (1000.0 * speed);
            if remaining <= 0.0 {
                break;
            }
            match rx.recv_timeout(Duration::from_secs_f64(remaining)) {
                Ok(input) => lane.accept(input?, elapsed_ms().clamp(now_ms, pass.end_ms))?,
                Err(mpsc::RecvTimeoutError::Timeout) => break,
                Err(mpsc::RecvTimeoutError::Disconnected) => return Ok(()),
            }
        }
        now_ms = pass.end_ms;
        let effects = lane.engine.complete_pass(pass.pass_id, now_ms)?.effects;
        for rank in effects.by_rank {
            let stats = &rank.effects.metrics;
            let current = (
                stats.running_requests,
                stats.waiting_requests,
                stats.cache_usage,
            );
            let tokens: Vec<Tokens> = rank
                .effects
                .outputs
                .into_iter()
                .filter_map(|out| lane.deliver(out))
                .collect();
            if current != metrics || !tokens.is_empty() {
                write_line(
                    &mut writer,
                    &serde_json::json!({"running":current.0,"waiting":current.1,"gpu_cache_usage_perc":current.2,"outputs":tokens}),
                )?;
                metrics = current;
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    fn test_lane() -> Lane {
        Lane::new(&Config {
            prefill_tokens_s: 200.0,
            decode_tokens_s: 10.0,
            concurrency_slowdown: 0.15,
            time_factor: 10.0,
            max_num_seqs: 2,
            max_num_batched_tokens: 32,
            max_model_len: 128,
            block_size: 16,
            num_gpu_blocks: 8,
        })
        .unwrap()
    }

    #[test]
    fn concurrent_requests_share_one_engine_and_cancel_during_a_pass() {
        let mut lane = test_lane();
        for id in 1..=3 {
            lane.accept(
                Input::Submit {
                    id,
                    prompt_tokens: 8,
                    output_tokens: 33,
                },
                0.0,
            )
            .unwrap();
        }
        let mut now_ms = 0.0;
        let mut delivered = HashMap::<u32, Vec<usize>>::new();
        let mut peak_waiting = 0;
        // Observe native queuing first; then cancel one request during an in-flight pass.
        for iteration in 0..100 {
            let Some(pass) = lane.engine.execute_pass(now_ms).unwrap() else {
                break;
            };
            if iteration == 1 {
                lane.accept(Input::Cancel { cancel: 1 }, now_ms).unwrap();
            }
            now_ms = pass.end_ms;
            let completion = lane.engine.complete_pass(pass.pass_id, now_ms).unwrap();
            for rank in completion.effects.by_rank {
                peak_waiting = peak_waiting.max(rank.effects.metrics.waiting_requests);
                for output in rank.effects.outputs {
                    if let Some(frame) = lane.deliver(output) {
                        delivered.entry(frame.id).or_default().push(frame.tokens);
                        assert!(!frame.rejected);
                        if iteration >= 1 {
                            assert_ne!(frame.id, 1);
                        }
                    }
                }
            }
        }
        assert!(lane.streams.is_empty());
        assert!(peak_waiting > 0);
        assert_eq!(delivered[&2], [1, 16, 16]);
        assert_eq!(delivered[&3], [1, 16, 16]);
    }

    #[test]
    fn costs_use_actual_scheduled_tokens_and_batch_size() {
        let timing = ProfileTiming {
            prefill_tokens_s: 200.0,
            decode_tokens_s: 10.0,
            concurrency_slowdown: 0.15,
        };
        assert_eq!(
            timing.predict_prefill_totals_ms(1, 200, 30).unwrap(),
            1000.0
        );
        assert!((timing.predict_prefill_totals_ms(2, 400, 0).unwrap() - 1150.0).abs() < 1e-10);
        assert!((timing.predict_decode_ms(2, 0, 0, 0).unwrap() - 115.0).abs() < 1e-10);
        assert_eq!(timing.predict_decode_ms(0, 0, 0, 0).unwrap(), 0.0);
    }
}
