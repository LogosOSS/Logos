-- Run after the role seed in the isolated screenshots database. The application
-- groups these successful settlements and delivers them to the Logos Admin inbox.
INSERT INTO log_entry (
    timestamp_request, timestamp_response, model_name, provider_id, result_status,
    settled_cost_micro_cents, cost_finalized, billing_issue, environment, request_id
)
SELECT '2026-03-19 10:15:00+00'::timestamptz, '2026-03-19 10:15:01+00'::timestamptz,
       example.model_name, p.id, 'success', example.amount, true, example.issue,
       'docs-billing-notices', example.request_id
FROM providers p
CROSS JOIN (VALUES
    ('docs-image', 'unknown_price', NULL::bigint, 'docs-notice-unknown'),
    ('docs-chat', 'fallback_missing_usage', 1000000::bigint, 'docs-notice-estimate-1'),
    ('docs-chat', 'fallback_missing_usage', 1000000::bigint, 'docs-notice-estimate-2')
) AS example(model_name, issue, amount, request_id)
WHERE p.name = 'Docs Cloud (EU)' AND p.base_url = 'https://example.invalid/openai'
ON CONFLICT (request_id) WHERE request_id IS NOT NULL DO NOTHING;
