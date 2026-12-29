-- Example AI workflows for one team, to try the Workflows tab without the full demo seed.
--
--   docker exec -i logos-db psql -U postgres -d logosdb -v ON_ERROR_STOP=1 -v team=Artemis \
--       < docs/seed/workflow-example.sql
--
-- The LLM call sites are real: the Hyperion services of the public ls1intum/Artemis repository
-- (file and line on branch develop). The SLO proposals, review states, tags and trigger texts are
-- invented examples; no agent produced this analysis.
--
-- Idempotent: it replaces its own rows (analysis commit 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678') and touches nothing
-- else, including the repositories of other teams. To remove the example, run it with -v remove=1. The old placeholder repository
-- 'example/workflow-demo' of an earlier version of this script is removed as well.

BEGIN;

DELETE FROM ai_llm_call_recommendations
WHERE analysis_id IN (SELECT id FROM ai_workflow_analyses WHERE commit_sha = 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678');
DELETE FROM ai_workflows
WHERE analysis_id IN (SELECT id FROM ai_workflow_analyses WHERE commit_sha = 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678');
DELETE FROM ai_workflow_analyses WHERE commit_sha = 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678';
DELETE FROM team_repositories tr
WHERE tr.team_id = (SELECT id FROM teams WHERE name = :'team')
  AND (tr.repo_slug = 'example/workflow-demo'
       OR (tr.repo_slug = 'ls1intum/Artemis'
           AND NOT EXISTS (SELECT 1 FROM ai_workflow_analyses a WHERE a.team_repository_id = tr.id)));

\if :{?remove}
COMMIT;
\quit
\endif

INSERT INTO team_repositories (team_id, repo_url, repo_slug, branch, paths)
SELECT t.id, 'https://github.com/ls1intum/Artemis.git', 'ls1intum/Artemis', 'develop',
       '["src/main/java/de/tum/cit/aet/artemis/hyperion"]'::jsonb
FROM teams t
WHERE t.name = :'team'
  AND NOT EXISTS (
      SELECT 1 FROM team_repositories x WHERE x.team_id = t.id AND x.repo_slug = 'ls1intum/Artemis'
  );

INSERT INTO ai_workflow_analyses (team_id, team_repository_id, commit_sha, status, source, finished_at)
SELECT tr.team_id, tr.id, 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678', 'succeeded', 'agent', now() - interval '5 minutes'
FROM team_repositories tr
JOIN teams t ON t.id = tr.team_id
WHERE t.name = :'team' AND tr.repo_slug = 'ls1intum/Artemis';

INSERT INTO ai_workflows (analysis_id, name, trigger_summary, diagram_mermaid, sort_order)
SELECT a.id, w.name, w.trigger_summary, w.diagram, w.sort_order
FROM ai_workflow_analyses a
JOIN (VALUES
    ('Consistency check', 'Instructor starts a consistency check on an exercise', 0, $mm$flowchart LR
  A["Instructor starts check"] --> B["Structural check"]
  A --> C["Semantic check"]
  B --> D["Verify issues"]
  C --> D
  D --> E["Show issues"]$mm$),
    ('Exercise checklist', 'Instructor opens the checklist of an exercise', 1, $mm$flowchart LR
  A["Instructor opens checklist"] --> B["Infer competencies"]
  A --> C["Analyse difficulty"]
  A --> D["Analyse quality"]
  B --> E["Show checklist"]
  C --> E
  D --> E
  E --> F["Apply checklist action"]$mm$),
    ('Problem statement editing', 'Instructor edits the problem statement of a programming exercise', 2, $mm$flowchart LR
  A["Instructor opens editor"] --> B["Generate problem statement"]
  A --> C["Rewrite problem statement"]
  A --> D["Refine problem statement"]
  D --> E["Refine selected part"]$mm$),
    ('Quiz question generation', 'Instructor asks for quiz questions', 3, $mm$flowchart LR
  A["Instructor asks for questions"] --> B["Generate quiz questions"]
  B --> C["Instructor reviews"]
  C --> D["Refine quiz question"]$mm$),
    ('FAQ writing', 'Instructor writes or edits a course FAQ', 4, $mm$flowchart LR
  A["Instructor writes FAQ"] --> B["Rewrite FAQ"]
  B --> C["Check FAQ consistency"]
  C --> D["Save FAQ"]$mm$)
) AS w(name, trigger_summary, sort_order, diagram) ON true
WHERE a.commit_sha = 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678';

-- One row per LLM call. workflow NULL = the agent found the call but placed it in no workflow, so
-- the call has no step and no tag.
CREATE TEMP TABLE example_calls ON COMMIT DROP AS
SELECT * FROM (VALUES
    ('Consistency check', 'Structural check', 0, 'consistency-structural', 'B', 'HyperionConsistencyCheckService.java', 253, 'gpt-5-mini', 'ux-high-prio', 'pending', NULL, 'The instructor waits for the result in the exercise editor.'),
    ('Consistency check', 'Semantic check', 1, 'consistency-semantic', 'C', 'HyperionConsistencyCheckService.java', 289, 'gpt-5-mini', 'ux-high-prio', 'pending', NULL, 'Runs in parallel with the structural check.'),
    ('Consistency check', 'Verify issues', 2, 'consistency-verify', 'D', 'HyperionConsistencyCheckService.java', 329, 'gpt-5', 'ux-high-prio', 'accepted', 'ux-high-prio', 'Filters false alarms before the instructor sees them.'),
    ('Exercise checklist', 'Infer competencies', 0, 'checklist-competencies', 'B', 'HyperionChecklistService.java', 574, 'gpt-5-mini', 'ux-background', 'pending', NULL, 'A suggestion the instructor can take later.'),
    ('Exercise checklist', 'Analyse difficulty', 1, 'checklist-difficulty', 'C', 'HyperionChecklistService.java', 642, 'gpt-5-mini', 'ux-high-prio', 'pending', NULL, 'Shown when the checklist opens.'),
    ('Exercise checklist', 'Analyse quality', 2, 'checklist-quality', 'D', 'HyperionChecklistService.java', 701, 'gpt-5-mini', 'ux-high-prio', 'pending', NULL, 'Shown when the checklist opens.'),
    ('Exercise checklist', 'Apply checklist action', 3, 'checklist-apply-action', 'F', 'HyperionChecklistService.java', 358, 'gpt-5', 'ux-high-prio', 'overridden', 'ux-critical', 'The instructor clicked an action and waits for the change.'),
    ('Problem statement editing', 'Generate problem statement', 0, 'problem-generate', 'B', 'HyperionProblemStatementGenerationService.java', 97, 'gpt-5', 'ux-high-prio', 'accepted', 'ux-high-prio', 'The instructor waits for the first draft.'),
    ('Problem statement editing', 'Rewrite problem statement', 1, 'problem-rewrite', 'C', 'HyperionProblemStatementRewriteService.java', 92, 'gpt-5-mini', 'ux-high-prio', 'accepted', 'ux-high-prio', 'The instructor waits for the new text.'),
    ('Problem statement editing', 'Refine problem statement', 2, 'problem-refine', 'D', 'HyperionProblemStatementRefinementService.java', 131, 'gpt-5', 'ux-high-prio', 'pending', NULL, 'The instructor waits in the editor.'),
    ('Problem statement editing', 'Refine selected part', 3, 'problem-refine-targeted', 'E', 'HyperionProblemStatementRefinementService.java', 205, 'gpt-5-mini', 'ux-critical', 'overridden', 'ux-high-prio', 'Runs on every selection, so Critical would crowd out other requests; confirmed at High.'),
    ('Quiz question generation', 'Generate quiz questions', 0, 'quiz-generate', 'B', 'HyperionQuizQuestionGenerationService.java', 124, 'gpt-5', 'ux-high-prio', 'pending', NULL, 'The instructor waits for the questions.'),
    ('Quiz question generation', 'Refine quiz question', 1, 'quiz-refine', 'D', 'HyperionQuizQuestionGenerationService.java', 274, 'gpt-5-mini', 'ux-high-prio', 'pending', NULL, 'One question at a time, on request.'),
    ('FAQ writing', 'Rewrite FAQ', 0, 'faq-rewrite', 'B', 'HyperionFaqRewriteService.java', 102, 'gpt-5-mini', 'ux-high-prio', 'accepted', 'ux-high-prio', 'The instructor waits for the text.'),
    ('FAQ writing', 'Check FAQ consistency', 1, 'faq-consistency', 'C', 'HyperionFaqRewriteService.java', 152, 'gpt-5-mini', 'ux-background', 'accepted', 'ux-background', 'A check after saving; nobody waits.'),
    (NULL, 'Generate assessment criteria', 0, NULL, NULL, 'HyperionAssessmentCriteriaGenerationService.java', 102, 'gpt-5-mini', 'ux-high-prio', 'pending', NULL, 'Found by the agent, but without a workflow.')
) AS c(workflow, step, sort_order, tag, node, file, line, model, slo, status, confirmed, why);

INSERT INTO ai_workflow_steps (workflow_id, team_id, name, sort_order, tag, node_id, recommended_slo, confirmed_slo)
SELECT w.id, a.team_id, c.step, c.sort_order, c.tag, c.node, c.slo, c.confirmed
FROM ai_workflow_analyses a
JOIN ai_workflows w ON w.analysis_id = a.id
JOIN example_calls c ON c.workflow = w.name
WHERE a.commit_sha = 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678';

INSERT INTO ai_llm_call_recommendations (
    analysis_id, workflow_id, step_id, team_id, file_path, start_line, end_line, code_url, detected_model,
    recommended_slo, objective_priority, confidence, justification, review_status,
    confirmed_slo, confirmed_objective_priority, reviewed_at
)
SELECT a.id, w.id, st.id, a.team_id,
       'src/main/java/de/tum/cit/aet/artemis/hyperion/service/' || c.file, c.line, c.line,
       'https://github.com/ls1intum/Artemis/blob/develop/src/main/java/de/tum/cit/aet/artemis/hyperion/service/'
           || c.file || '#L' || c.line,
       c.model, c.slo,
       CASE c.slo WHEN 'ux-critical' THEN '["latency","quality","price"]'
                  WHEN 'ux-high-prio' THEN '["quality","latency","price"]'
                  ELSE '["price","quality","latency"]' END::jsonb,
       0.7 + (c.line % 20) / 100.0, c.why, c.status,
       c.confirmed,
       CASE WHEN c.confirmed IS NULL THEN NULL
            ELSE CASE c.confirmed WHEN 'ux-critical' THEN '["latency","quality","price"]'
                                  WHEN 'ux-high-prio' THEN '["quality","latency","price"]'
                                  ELSE '["price","quality","latency"]' END::jsonb END,
       CASE WHEN c.status = 'pending' THEN NULL ELSE now() - interval '1 minute' END
FROM ai_workflow_analyses a
JOIN example_calls c ON true
LEFT JOIN ai_workflows w ON w.analysis_id = a.id AND w.name = c.workflow
LEFT JOIN ai_workflow_steps st ON st.workflow_id = w.id AND st.name = c.step
WHERE a.commit_sha = 'a1b2c3d4e5f60718293a4b5c6d7e8f9012345678';

COMMIT;
