-- Four workflow steps for one team, to check that a request's X-Logos-Workflow-Tag reaches the queue tier
-- of its step (scripts/slo-queue-check.py).
--
--   docker exec -i logos-db psql -U postgres -d logosdb -v ON_ERROR_STOP=1 -v team="SLO Queue Test" \
--       < docs/seed/queue-test.sql
--
-- Tags: qt-critical (ux-critical), qt-high (ux-high-prio), qt-background (ux-background), qt-unconfirmed (no
-- confirmed SLO, so it runs as background). With -v collide=1 the tag qt-critical is confirmed as
-- ux-background instead: a second team that reuses another team's tag must not get that team's tier.
-- Idempotent per team; -v remove=1 removes that team's rows.

BEGIN;

DELETE FROM ai_workflows
WHERE analysis_id IN (
    SELECT a.id FROM ai_workflow_analyses a JOIN teams t ON t.id = a.team_id
    WHERE t.name = :'team' AND a.commit_sha LIKE 'queuetest%');
DELETE FROM ai_workflow_analyses a USING teams t
WHERE t.id = a.team_id AND t.name = :'team' AND a.commit_sha LIKE 'queuetest%';
DELETE FROM team_repositories tr USING teams t
WHERE t.id = tr.team_id AND t.name = :'team' AND tr.repo_slug LIKE 'example/slo-queue-test%';

\if :{?remove}
COMMIT;
\quit
\endif

INSERT INTO team_repositories (team_id, repo_url, repo_slug, branch, paths)
SELECT t.id, 'https://github.com/example/slo-queue-test-' || t.id || '.git', 'example/slo-queue-test-' || t.id,
       'main', '[]'::jsonb
FROM teams t WHERE t.name = :'team';

INSERT INTO ai_workflow_analyses (team_id, team_repository_id, commit_sha, status, source, finished_at)
SELECT tr.team_id, tr.id, 'queuetest' || tr.team_id, 'succeeded', 'agent', now()
FROM team_repositories tr JOIN teams t ON t.id = tr.team_id
WHERE t.name = :'team' AND tr.repo_slug LIKE 'example/slo-queue-test%';

INSERT INTO ai_workflows (analysis_id, name, trigger_summary, diagram_mermaid, sort_order)
SELECT a.id, 'Queue test', 'Requests that send one of the qt- tags', $mm$flowchart LR
  A["Request with tag"] --> B["Queue tier of its step"]$mm$, 0
FROM ai_workflow_analyses a JOIN teams t ON t.id = a.team_id
WHERE t.name = :'team' AND a.commit_sha LIKE 'queuetest%';

\if :{?collide}
\set critical_slo ux-background
\else
\set critical_slo ux-critical
\endif

INSERT INTO ai_workflow_steps (workflow_id, team_id, name, sort_order, tag, recommended_slo, confirmed_slo)
SELECT w.id, a.team_id, s.name, s.ord, s.tag, s.slo, s.confirmed
FROM ai_workflow_analyses a
JOIN teams t ON t.id = a.team_id
JOIN ai_workflows w ON w.analysis_id = a.id
JOIN (VALUES
    ('Critical step', 0, 'qt-critical', 'ux-critical', :'critical_slo'),
    ('High step', 1, 'qt-high', 'ux-high-prio', 'ux-high-prio'),
    ('Background step', 2, 'qt-background', 'ux-background', 'ux-background'),
    ('Unconfirmed step', 3, 'qt-unconfirmed', 'ux-critical', NULL)
) AS s(name, ord, tag, slo, confirmed) ON true
WHERE t.name = :'team' AND a.commit_sha LIKE 'queuetest%';

-- One LLM call per step, so the SLO of a step can be reviewed through the web service. The three confirmed steps
-- are accepted; the unconfirmed one is pending.
INSERT INTO ai_llm_call_recommendations (
    analysis_id, workflow_id, step_id, team_id, file_path, start_line, end_line, detected_model,
    recommended_slo, objective_priority, confidence, justification, review_status,
    confirmed_slo, confirmed_objective_priority, reviewed_at
)
SELECT a.id, w.id, st.id, a.team_id, 'src/' || st.tag || '.py', 10, 20, 'mlx-community/Qwen3.8-27B-4bit',
       st.recommended_slo, '["quality","latency","price"]'::jsonb, 0.8, 'Queue test call',
       CASE WHEN st.confirmed_slo IS NULL THEN 'pending' ELSE 'accepted' END,
       st.confirmed_slo,
       CASE WHEN st.confirmed_slo IS NULL THEN NULL ELSE '["quality","latency","price"]'::jsonb END,
       CASE WHEN st.confirmed_slo IS NULL THEN NULL ELSE now() END
FROM ai_workflow_analyses a
JOIN teams t ON t.id = a.team_id
JOIN ai_workflows w ON w.analysis_id = a.id
JOIN ai_workflow_steps st ON st.workflow_id = w.id
WHERE t.name = :'team' AND a.commit_sha LIKE 'queuetest%';

COMMIT;
