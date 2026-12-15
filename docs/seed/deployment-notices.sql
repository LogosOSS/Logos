-- Illustrative deployment notifications for the isolated documentation stack.
-- These rows do not describe a real deployment of Logos.
--
-- Idempotent. Apply it after deployments.sql, because it reads the plans #139 to #142 of that seed:
--   docker exec -i doks-db psql -U postgres -d logosdb < docs/seed/deployment-notices.sql
--
-- Logos sends one notification to the Logos admins when a deployment ends (DeploymentNotifier). This seed writes the
-- same rows for the four seeded deployments, in the same wording:
--   #139 1.0.0   succeeded:   "Now runs 1.0.0 · 2/2 deployers updated"
--   #140 1.0.1   rolled back: "1/2 deployers updated · <first line of the reason>"
--   #141 1.0.12  failed:      "0/2 deployers updated · <first line of the reason>"
--   #142 a build of main (tagged with its commit hash) succeeded: "Now runs a new version · 3/3 deployers updated"
-- A body has at most 100 characters. A commit hash reads "a new version".
BEGIN;

DO $$
BEGIN
    IF (SELECT count(*) FROM deployment_plans WHERE number BETWEEN 139 AND 142) <> 4 THEN
        RAISE EXCEPTION 'The deployments #139 to #142 are missing: apply deployments.sql first';
    END IF;
END $$;

-- Wipe the previous run. The recipients and the read marks go with their notifications.
DELETE FROM notifications
WHERE event_key IN (SELECT 'deployment-plan:' || id FROM deployment_plans WHERE number BETWEEN 139 AND 142);

WITH counts AS (
    SELECT p.id, p.number, p.tag, p.status, p.reason, p.finished_at,
           count(s.id) FILTER (WHERE s.status IN ('succeeded', 'unchanged')) AS updated,
           count(s.id) AS total
    FROM deployment_plans p
    JOIN deployment_steps s ON s.plan_id = p.id
    WHERE p.number BETWEEN 139 AND 142
    GROUP BY p.id
), texts AS (
    SELECT c.*,
           CASE WHEN c.tag ~ '^[0-9a-f]{40}$' THEN 'a new version' ELSE c.tag END AS version,
           split_part(c.reason, E'\n', 1) AS first_line
    FROM counts c
), bodies AS (
    SELECT t.*,
           CASE WHEN t.status = 'succeeded'
                THEN 'Now runs ' || t.version || ' · ' || t.updated || '/' || t.total || ' deployers updated'
                ELSE t.updated || '/' || t.total || ' deployers updated · ' || t.first_line
           END AS text
    FROM texts t
)
INSERT INTO notifications (type, title, body, payload, source, event_key, created_at)
SELECT CASE WHEN b.status = 'succeeded' THEN 'deployment' ELSE 'deployment_failed' END,
       'Deployment #' || b.number || ' ' || replace(b.status::text, '_', ' '),
       CASE WHEN length(b.text) > 100 THEN left(b.text, 99) || '…' ELSE b.text END,
       jsonb_build_object('plan_id', b.id, 'number', b.number, 'tag', b.tag, 'outcome', b.status,
                          'updated', b.updated, 'total', b.total, 'reason', b.reason),
       'webservice',
       'deployment-plan:' || b.id,
       b.finished_at
FROM bodies b;

INSERT INTO notification_recipients (notification_id, recipient_kind, recipient_role)
SELECT n.id, 'role', 'logos_admin'
FROM notifications n
WHERE n.event_key IN (SELECT 'deployment-plan:' || id FROM deployment_plans WHERE number BETWEEN 139 AND 142);

COMMIT;
