package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import java.math.BigDecimal;
import java.math.RoundingMode;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;
import java.util.StringJoiner;

import com.fasterxml.jackson.databind.JsonNode;

/** Describe the captured round, including results produced before the switch to latency selection. */
record BenchmarkNotice(JsonNode result) {

    String title() {
        String status = result.path("status").asText();
        return switch (status) {
            case "adoption_failed" -> "Nightly configuration adoption failed";
            case "capacity_deferred" -> "Nightly benchmark deferred";
            default -> status.startsWith("interrupted") ? "Nightly benchmark interrupted" : "Nightly benchmark finished";
        };
    }

    String body() {
        String status = result.path("status").asText();
        String provider = result.path("provider_name").asText();
        if ("adoption_failed".equals(status)) return failedAdoption(provider);
        var lines = new ArrayList<String>();
        lines.add(provider + " · " + result.path("successful_configurations").asInt() + " successful configurations");
        lines.add(switch (status) {
            case "interrupted_recovered" -> "Benchmark interrupted; worker configuration recovered.";
            case "interrupted_recovery" -> "Benchmark interrupted; worker recovery in progress.";
            case "recovery_required" -> "Benchmark interrupted; worker recovery requires attention.";
            case "interrupted" -> "Benchmark interrupted.";
            case "completed" -> "Benchmark completed.";
            case "capacity_deferred" -> "Benchmark deferred pending GPU capacity.";
            default -> status.isBlank() ? "Benchmark did not finish."
                : Character.toUpperCase(status.charAt(0)) + status.substring(1).replace('_', ' ').toLowerCase(Locale.ROOT) + ".";
        });
        String reason = result.path("interruption_reason").asText("");
        if (!reason.isBlank()) lines.add("Last interruption: " + sentence(reason));
        int retries = result.path("recovery_resumes").asInt();
        if (retries > 0) lines.add("Retry rounds scheduled after recovery: " + retries + ".");
        if (result.path("recovery_retry_limit_reached").asBoolean()) lines.add("The nightly retry limit was reached.");
        var adopted = result.path("production_adoption").path("benchmark_id");
        if (adopted.isNumber()) {
            lines.add("Worker confirmed configuration from benchmark #" + adopted + " on the running lane.");
        } else if (!"recovery_required".equals(status) && !"interrupted_recovery".equals(status)) {
            lines.add("Production settings restored.");
        }
        if (result.hasNonNull("benchmark_id")) lines.add(measurement());
        return String.join("\n", lines);
    }

    private boolean latencyPolicy() {
        return "end_to_end_latency_v1".equals(result.path("selection_policy").asText());
    }

    private String measurement() {
        long id = result.get("benchmark_id").asLong();
        if (id == result.path("baseline_id").asLong(-1)) return baseline(id);
        var parts = new StringJoiner(" ").add("Benchmark #" + id + ".");
        if (latencyPolicy()) {
            String latency = latency(true);
            if (!latency.isBlank()) parts.add(latency + " (baseline → result).");
        } else if (hasRates()) {
            parts.add(format("%.1f tok/s (%+.1f%% vs. the same-round baseline of %.1f tok/s).",
                result.get("throughput").asDouble(), gain(), result.get("baseline_throughput").asDouble()));
        }
        var changes = new StringJoiner(" · ");
        for (var change : result.path("changes")) {
            var before = change.path("before");
            var after = change.path("after");
            String parameter = change.path("parameter").asText();
            changes.add(switch (parameter) {
                case "enable_prefix_caching" -> "Prefix caching: " + state(before) + " → " + state(after);
                case "speculative_config" -> "Speculative decoding: " + preset(before) + " → " + preset(after);
                default -> parameter + ": " + before.asText("auto") + " → " + after.asText("auto");
            });
        }
        if (changes.length() > 0) parts.add(changes + ".");
        return parts.toString();
    }

    private String baseline(long id) {
        var parts = new StringJoiner(" ").add("Round baseline #" + id + ".");
        if (latencyPolicy()) {
            String timings = latency(false);
            if (!timings.isBlank()) parts.add(timings + ".");
            int trials = result.path("measured_trial_count").asInt(-1);
            parts.add(switch (trials) {
                case -1 -> "No qualifying trial was recorded in this round.";
                case 0 -> "No trial completed in this round.";
                case 1 -> "The measured trial did not qualify in this round.";
                default -> "None of the " + trials + " measured trials qualified in this round.";
            });
        } else if (result.hasNonNull("throughput")) {
            parts.add(format("%.1f tok/s.", result.get("throughput").asDouble()));
        }
        return parts.toString();
    }

    private String failedAdoption(String provider) {
        var params = result.path("parameters");
        var settings = new StringJoiner(" · ").add(provider).add("Benchmark #" + result.path("benchmark_id"));
        for (String key : List.of("max_num_seqs", "max_num_batched_tokens", "kv_cache_dtype")) {
            if (!params.has(key)) continue;
            String label = switch (key) {
                case "max_num_seqs" -> "Max sequences";
                case "max_num_batched_tokens" -> "Max batched tokens";
                default -> "KV cache dtype";
            };
            settings.add(label + " " + params.get(key).asText());
        }
        if (params.has("enable_prefix_caching")) {
            settings.add("Prefix caching " + (params.get("enable_prefix_caching").asBoolean() ? "on" : "off"));
        }
        if (params.has("speculative_config")) settings.add("Speculative decoding " + preset(params.get("speculative_config")));
        String measured = "Measurement unavailable.";
        if (latencyPolicy()) {
            String latency = latency(true);
            measured = (latency.isBlank() ? "Latency unavailable" : latency)
                + " (baseline #" + result.path("baseline_id") + " → result).";
        } else if (hasRates()) {
            measured = format("Measured %.1f tok/s (%+.1f%% vs. baseline #%d).",
                result.get("throughput").asDouble(), gain(), result.path("baseline_id").asLong());
        }
        return String.join("\n", settings.toString(), measured,
            "Could not apply the improved configuration. " + sentence(result.path("reason").asText()),
            "Check the nightly report for the status of the rollback.");
    }

    private boolean hasRates() {
        return result.path("throughput").isNumber() && result.path("baseline_throughput").asDouble() > 0;
    }

    private double gain() {
        return (result.get("throughput").asDouble() / result.get("baseline_throughput").asDouble() - 1) * 100;
    }

    private String latency(boolean compare) {
        var values = new StringJoiner(", ");
        for (String field : List.of("median_latency_ms", "p95_latency_ms")) {
            var before = result.path("baseline_" + field);
            var after = result.path(field);
            if (!after.isNumber() || (compare && !before.isNumber())) continue;
            String label = field.startsWith("median") ? "Median " : "p95 ";
            values.add(label + (compare ? decimal(before) + " → " + decimal(after) + " ms" : duration(after.decimalValue())));
        }
        return values.toString();
    }

    private static String decimal(JsonNode number) {
        return number.decimalValue().stripTrailingZeros().toPlainString();
    }

    private static String duration(BigDecimal ms) {
        if (ms.signum() > 0 && ms.doubleValue() < 1) return "<1 ms";
        if (ms.doubleValue() < 1000) return ms.setScale(0, RoundingMode.HALF_EVEN) + " ms";
        return ms.movePointLeft(3).setScale(ms.doubleValue() < 100000 ? 1 : 0, RoundingMode.HALF_EVEN)
            .stripTrailingZeros().toPlainString() + " s";
    }

    private static String format(String pattern, Object... args) {
        return String.format(Locale.ROOT, pattern, args);
    }

    private static String sentence(String reason) {
        return reason.endsWith(".") ? reason : reason + ".";
    }

    private static String state(JsonNode value) {
        return !value.isBoolean() ? "Not reported" : value.asBoolean() ? "Enabled" : "Disabled";
    }

    private static String preset(JsonNode value) {
        return switch (value.asText("")) {
            case "" -> "Off";
            case "{\"method\":\"mtp\",\"num_speculative_tokens\":3}" -> "MTP · 3 draft tokens";
            case "{\"method\":\"ngram\",\"num_speculative_tokens\":3,\"prompt_lookup_min\":2,\"prompt_lookup_max\":5}" ->
                "N-gram · 3 draft tokens";
            default -> "Custom";
        };
    }
}
