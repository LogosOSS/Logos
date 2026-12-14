package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import org.junit.jupiter.api.Test;

class BenchmarkNoticeTest {
    private final ObjectNode result = new ObjectMapper().createObjectNode()
        .put("provider_name", "node-a").put("status", "completed").put("successful_configurations", 2);
    private final BenchmarkNotice notice = new BenchmarkNotice(result);

    @Test
    void aRecoveredRunReportsTheInterruptionAndRetryBudget() {
        result.put("status", "interrupted_recovered").put("interruption_reason", "Lane unavailable.")
            .put("recovery_resumes", 2).put("recovery_retry_limit_reached", true).put("benchmark_id", 135);
        assertThat(notice.title()).isEqualTo("Nightly benchmark interrupted");
        assertThat(notice.body()).contains("worker configuration recovered.", "Last interruption: Lane unavailable.",
            "Retry rounds scheduled after recovery: 2.", "The nightly retry limit was reached.", "Benchmark #135.");
        result.put("status", "completed");
        assertThat(notice.body()).contains("Benchmark completed.", "Benchmark #135.", "Lane unavailable.");
    }

    @Test
    void aDeferredRunOrUnfinishedRecoveryDoesNotClaimSuccess() {
        result.put("status", "capacity_deferred");
        assertThat(notice.title()).isEqualTo("Nightly benchmark deferred");
        assertThat(notice.body()).contains("pending GPU capacity").doesNotContain("Benchmark #");
        result.put("status", "recovery_required");
        assertThat(notice.body()).contains("requires attention").doesNotContain("restored");
        result.put("status", "interrupted_recovery");
        assertThat(notice.body()).contains("recovery in progress").doesNotContain("restored");
        result.put("status", "interrupted");
        assertThat(notice.body()).contains("Benchmark interrupted.");
    }

    @Test
    void otherOutcomesKeepTheirOriginalDetailSentence() {
        result.put("status", "lease_lost");
        assertThat(notice.body()).contains("\nLease lost.\n");
        result.put("status", "window_closed");
        assertThat(notice.body()).contains("\nWindow closed.\n");
        result.put("status", "");
        assertThat(notice.body()).contains("Benchmark did not finish.");
    }

    @Test
    void onlyTheLinkedRoundsTimingsAndTrialsDescribeABaseline() {
        result.put("benchmark_id", 1).put("baseline_id", 1).put("selection_policy", "end_to_end_latency_v1")
            .put("median_latency_ms", 39867).put("p95_latency_ms", 70802);
        assertThat(notice.body()).endsWith("Round baseline #1. Median 39.9 s, p95 70.8 s. No qualifying trial was recorded in this round.");
        result.put("measured_trial_count", 0);
        assertThat(notice.body()).contains("No trial completed");
        result.put("measured_trial_count", 1).put("median_latency_ms", 0.1).put("p95_latency_ms", 150);
        assertThat(notice.body()).contains("Median <1 ms, p95 150 ms.", "The measured trial did not qualify");
        result.put("measured_trial_count", 3);
        assertThat(notice.body()).contains("None of the 3 measured trials qualified");
    }

    @Test
    void theAdoptedConfigurationShowsLatencyAndOnlyKnownPresetNames() {
        result.put("benchmark_id", 2).put("baseline_id", 1).put("selection_policy", "end_to_end_latency_v1")
            .put("median_latency_ms", 35.0).put("baseline_median_latency_ms", 45)
            .put("p95_latency_ms", 80).put("baseline_p95_latency_ms", 80);
        result.putObject("production_adoption").put("benchmark_id", 2);
        var changes = result.putArray("changes");
        changes.addObject().put("parameter", "max_num_seqs").put("before", 4).put("after", 5);
        changes.addObject().put("parameter", "enable_prefix_caching").put("before", false).put("after", true);
        changes.addObject().put("parameter", "speculative_config").put("before", "").put("after", "unknown preset");
        assertThat(notice.body()).contains("Worker confirmed configuration from benchmark #2",
            "Median 45 → 35 ms, p95 80 → 80 ms", "max_num_seqs: 4 → 5", "Prefix caching: Disabled → Enabled",
            "Speculative decoding: Off → Custom").doesNotContain("unknown preset", "restored");
        result.put("status", "adoption_failed").put("reason", "Lane unavailable");
        assertThat(notice.body()).contains("Median 45 → 35 ms", "baseline #1 → result", "Lane unavailable.");
    }

    @Test
    void throughputRunsCompareWithTheSameRoundEvenIfAdoptionFailed() {
        result.put("benchmark_id", 164).put("baseline_id", 160).put("throughput", 32.8).put("baseline_throughput", 22.9);
        assertThat(notice.body()).contains("+43.2% vs. the same-round baseline of 22.9 tok/s");
        result.put("status", "adoption_failed").put("reason", "Lane unavailable.");
        result.putObject("parameters").put("max_num_batched_tokens", 2304).put("max_num_seqs", 8)
            .put("kv_cache_dtype", "fp8").put("enable_prefix_caching", true)
            .put("speculative_config", "{\"method\":\"mtp\",\"num_speculative_tokens\":3}");
        assertThat(notice.title()).isEqualTo("Nightly configuration adoption failed");
        assertThat(notice.body()).contains("node-a · Benchmark #164 · Max sequences 8 · Max batched tokens 2304",
            "Prefix caching on", "MTP · 3 draft tokens", "32.8 tok/s (+43.2% vs. baseline #160)", "Lane unavailable.");
    }
}
