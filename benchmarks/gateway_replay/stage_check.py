"""Read settled direct-cloud phase timings for an exclusive benchmark ID window."""

import argparse
import json

from ledger_check import psql


def stages(low, high, *, expected_rows=None, expected_successes=None):
    """Return p50/p95/p99 (ms) using the same timestamps and ordered-success population as PROD.

    Pass optional expected counts from the replay/ledger check to validate window completeness.
    Empty windows, including direct-to-stub runs, have no sample and return null percentile arrays.
    """
    if type(low) is not int or type(high) is not int or not 0 <= low <= high:
        raise ValueError("Expected nonnegative integer bounds with low <= high")
    query = f"""
        WITH bounds AS (
            SELECT coalesce(max(id),0) AS committed_high FROM log_entry
        ), records AS MATERIALIZED (
            SELECT * FROM log_entry WHERE id>{low} AND id<={high}
        ), checked AS (
            SELECT count(*) AS rows, min(id) AS first_id, max(id) AS last_id,
                   count(*) FILTER(WHERE (api_key_id=501 AND team_id=501 AND user_id=501
                      AND provider_id=501 AND model_id=501 AND request_id LIKE 'gw-%') IS NOT TRUE)
                      AS wrong_fixture_rows,
                   count(*) FILTER(WHERE (result_status IN ('success','error') AND cost_finalized
                      AND timestamp_response IS NOT NULL) IS NOT TRUE) AS invalid_settlement_rows,
                   count(*) FILTER(WHERE result_status='success') AS successes,
                   count(*) FILTER(WHERE result_status='error') AS errors
              FROM records
        ), timings AS MATERIALIZED (
            SELECT extract(epoch FROM timestamp_forwarding-timestamp_request)*1000 AS admission,
                   extract(epoch FROM timestamp_provider_call-timestamp_forwarding)*1000 AS preparation,
                   extract(epoch FROM timestamp_response-timestamp_provider_response)*1000 AS completion,
                   extract(epoch FROM timestamp_response-timestamp_request
                                -(timestamp_provider_response-timestamp_provider_call))*1000 AS outside
              FROM records WHERE result_status='success' AND timestamp_request<=timestamp_forwarding
               AND timestamp_forwarding<=timestamp_provider_call
               AND timestamp_provider_call<=timestamp_provider_response
               AND timestamp_provider_response<=timestamp_response
        ), pct AS (
            SELECT count(*) AS successes_with_ordered_timestamps,
                   percentile_disc(ARRAY[.5,.95,.99]) WITHIN GROUP (ORDER BY admission) AS arrival_to_forward_ms,
                   percentile_disc(ARRAY[.5,.95,.99]) WITHIN GROUP (ORDER BY preparation) AS forward_to_provider_ms,
                   percentile_disc(ARRAY[.5,.95,.99]) WITHIN GROUP (ORDER BY completion) AS provider_end_to_response_ms,
                   percentile_disc(ARRAY[.5,.95,.99]) WITHIN GROUP (ORDER BY outside) AS outside_provider_ms
              FROM timings
        ), tail AS (
            SELECT count(*) AS requests,
                   round(sum(admission)*100/nullif(sum(outside),0),2) AS admission_pct,
                   round(sum(preparation)*100/nullif(sum(outside),0),2) AS preparation_pct,
                   round(sum(completion)*100/nullif(sum(outside),0),2) AS completion_pct
              FROM timings CROSS JOIN pct WHERE outside>=pct.outside_provider_ms[2]
        )
        SELECT json_build_object(
            'committed_high',(SELECT committed_high FROM bounds), 'window',(SELECT row_to_json(checked) FROM checked),
            'success_timing_p50_p95_p99',(SELECT row_to_json(pct) FROM pct),
            'outside_provider_slowest_5pct_components_by_summed_time',(SELECT row_to_json(tail) FROM tail))
    """
    result = json.loads(psql(query))
    counts = result["window"]
    n = result["success_timing_p50_p95_p99"]["successes_with_ordered_timestamps"]
    if high > result["committed_high"]:
        raise ValueError(f"Window end {high} exceeds committed ID {result['committed_high']}")
    if counts["invalid_settlement_rows"] or counts["wrong_fixture_rows"]:
        raise ValueError(f"Unexpected ledger state in ({low},{high}]: {counts}")
    if counts["successes"] != n:
        raise ValueError(f"Missing or out-of-order stage timestamps for {counts['successes']-n} successes")
    for name, expected in (("rows", expected_rows), ("successes", expected_successes)):
        if expected is not None and expected != counts[name]:
            raise ValueError(f"Expected {expected} {name} in ({low},{high}], observed {counts[name]}")
    return dict(low_exclusive=low, high_inclusive=high, **result)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("low", type=int)
    parser.add_argument("high", type=int)
    parser.add_argument("--expected-rows", type=int)
    parser.add_argument("--expected-successes", type=int)
    args = parser.parse_args()
    print(
        json.dumps(
            stages(args.low, args.high, expected_rows=args.expected_rows, expected_successes=args.expected_successes)
        )
    )
