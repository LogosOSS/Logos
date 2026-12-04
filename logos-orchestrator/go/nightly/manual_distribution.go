package nightly

import (
	"cmp"
	"math"
	"slices"
	"time"
)

type weightedPoint struct{ value, weight float64 }

var quantiles = map[string]float64{"p001": .001, "p01": .01, "p05": .05, "p10": .10, "p25": .25, "p50": .50, "p75": .75, "p90": .90, "p95": .95, "p99": .99, "p999": .999}

func sortObservations(values []weightedPoint) {
	slices.SortFunc(values, func(a, b weightedPoint) int { return cmp.Compare(a.value, b.value) })
}

func weightedSummary(values []weightedPoint, count int64) data {
	sortObservations(values)
	percentiles := data{}
	summary := data{"mean": 0.0, "median": 0.0, "mode": 0.0, "variance": 0.0, "std_dev": 0.0, "min": 0.0, "max": 0.0, "count": count, "total_sum": 0.0, "percentiles": percentiles, "pdf": nil, "mean_ci": nil, "percentile_cis": nil}
	for name := range quantiles {
		percentiles[name] = 0.0
	}
	if len(values) == 0 {
		return summary
	}
	distinct := values[:0]
	var weight, sum float64
	for _, v := range values {
		weight += v.weight
		sum += v.value * v.weight
		last := len(distinct) - 1
		if last >= 0 && distinct[last].value == v.value {
			distinct[last].weight += v.weight
		} else {
			distinct = append(distinct, v)
		}
	}
	mean := sum / weight
	var variance, modeWeight, cumulative float64
	for _, v := range distinct {
		variance += (v.value - mean) * (v.value - mean) * v.weight / weight
		if v.weight > modeWeight {
			summary["mode"], modeWeight = v.value, v.weight
		}
		next := cumulative + v.weight
		for name, q := range quantiles {
			if threshold := q * weight; cumulative < threshold && threshold <= next {
				percentiles[name] = v.value
			}
		}
		cumulative = next
	}
	summary["mean"], summary["median"], summary["variance"], summary["std_dev"] = mean, percentiles["p50"], variance, math.Sqrt(variance)
	summary["min"], summary["max"], summary["total_sum"] = distinct[0].value, distinct[len(distinct)-1].value, mean*float64(count)
	return summary
}

func successfulSummary(values []weightedPoint, count int64) data {
	stats, empty := weightedSummary(values, count), weightedSummary(nil, 0)
	return data{"total": stats, "successful": stats, "errored": empty, "incomplete": empty}
}

func distribution(values []float64) data {
	samples := make([]weightedPoint, len(values))
	for i, v := range values {
		samples[i] = weightedPoint{v, 1}
	}
	return successfulSummary(samples, int64(len(samples)))
}

// GuideLLM distributes accounted tokens across the first and last generation
// iterations. Rates are weighted by their time intervals across all requests.
func replayTokenRates(samples []replaySample, start, end time.Time) data {
	duration := end.Sub(start).Seconds()
	events := []weightedPoint{{0, 0}, {duration, 0}}
	var total int64
	for _, sample := range samples {
		base := sample.Start.Sub(start).Seconds()
		total += sample.Tokens
		if sample.Iterations < 2 || !sample.Content {
			elapsed := sample.Latency
			if sample.Content {
				elapsed = sample.Last
			}
			events = append(events, weightedPoint{base + elapsed, float64(sample.Tokens)})
			continue
		}
		first := min(1.0, float64(sample.Tokens))
		events = append(events, weightedPoint{base + sample.TTFT, first})
		if sample.Tokens <= 1 {
			continue
		}
		spacing := (sample.Last - sample.TTFT) / float64(sample.Iterations-1)
		tokens := (float64(sample.Tokens) - first) / float64(sample.Iterations-1)
		for i := 1; i < sample.Iterations; i++ {
			events = append(events, weightedPoint{base + sample.TTFT + float64(i)*spacing, tokens})
		}
	}
	sortObservations(events)
	merged := events[:0]
	for _, e := range events {
		last := len(merged) - 1
		if last >= 0 && e.value-merged[last].value <= .0001 {
			merged[last].weight += e.weight
		} else {
			merged = append(merged, e)
		}
	}
	if len(merged) < 2 {
		return successfulSummary(nil, int64(len(merged)))
	}
	rates := make([]weightedPoint, len(merged))
	for i, e := range merged {
		previous := merged[max(i-1, 0)].value
		next := merged[min(i+1, len(merged)-1)].value
		interval := (next - previous) / 2
		if i == len(merged)-1 {
			interval = max(interval, 1e-6)
		}
		rates[i] = weightedPoint{e.weight / interval, interval}
	}
	return successfulSummary(rates, total)
}
