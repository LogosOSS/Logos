-- Illustrative fleet for the Fleet security role-guide shots on the isolated documentation stack.
-- Hosts use example.org names and advisory IDs use the CVE-2099 range. The rows do not describe a real fleet.
-- Apply with: PGPASSWORD=root psql -X -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 15432 -U postgres -d logosdb -f docs/seed/fleet-security.sql
-- The fingerprints are any non-null text. The documentation logos-agent runs with `--lifespan off`,
-- so no poller computes them and nothing queues these rows again.
BEGIN;

CREATE TEMP TABLE docs_images (name TEXT PRIMARY KEY, id TEXT NOT NULL) ON COMMIT DROP;
INSERT INTO docs_images VALUES
  ('nginx',   'sha256:' || md5('docs-fleet-nginx')   || md5('docs-fleet-nginx-2')),
  ('db',      'sha256:' || md5('docs-fleet-db')      || md5('docs-fleet-db-2')),
  ('sidecar', 'sha256:' || md5('docs-fleet-sidecar') || md5('docs-fleet-sidecar-2')),
  ('legacy',  'sha256:' || md5('docs-fleet-legacy')  || md5('docs-fleet-legacy-2'));

-- Remove the rows of an earlier run. Containers go with their hosts.
DELETE FROM security_fleet_assessments WHERE advisory_id LIKE 'CVE-2099-%';
DELETE FROM security_fleet_findings WHERE advisory_id LIKE 'CVE-2099-%';
DELETE FROM security_fleet_advisories WHERE advisory_id LIKE 'CVE-2099-%';
DELETE FROM security_fleet_host_scans WHERE host_key IN (SELECT key FROM security_fleet_hosts WHERE source = 'docs-example-source');
DELETE FROM security_fleet_hosts WHERE source = 'docs-example-source';
DELETE FROM security_fleet_images WHERE image_id IN (SELECT id FROM docs_images);
DELETE FROM security_fleet_sources WHERE source = 'docs-example-source';
DELETE FROM security_fleet_notes WHERE created_by = 'docs-role-screenshots';

INSERT INTO security_fleet_sources (source, last_observed_at, last_complete_at)
VALUES ('docs-example-source', now() - interval '10 minutes', now() - interval '10 minutes');

INSERT INTO security_fleet_hosts
  (key, source, kind, display_name, groups, inventory_ref, coverage, coverage_reason, facts, observed_at, removed_at)
SELECT h.key, 'docs-example-source', h.kind, h.display_name, h.groups::jsonb, h.ref, h.coverage, h.reason,
       jsonb_build_object(
         'os', jsonb_build_object('id', 'debian', 'version_id', '12', 'arch', 'amd64', 'pretty_name', 'Debian GNU/Linux 12'),
         'kernel', '6.1.0-28-amd64',
         'packages', jsonb_build_object('openssl', '3.0.15-1', 'curl', '7.88.1-10'),
         'docker', jsonb_build_object('version', '27.3.1', 'state', 'ok')),
       h.observed, h.removed
FROM (VALUES
  ('web01.example.org',   'vm',       'web01',   '{"cluster":"cluster-a","system":"web"}',   'vm/web01',   'ok',     NULL, now() - interval '10 minutes', NULL::timestamptz),
  ('web02.example.org',   'vm',       'web02',   '{"cluster":"cluster-a","system":"web"}',   'vm/web02',   'ok',     NULL, now() - interval '10 minutes', NULL),
  ('web03.example.org',   'vm',       'web03',   '{"cluster":"cluster-a","system":"web"}',   'vm/web03',   'ok',     NULL, now() - interval '10 minutes', NULL),
  ('db01.example.org',    'physical', 'db01',    '{"cluster":"cluster-b","system":"db"}',    'host/db01',  'ok',     NULL, now() - interval '10 minutes', NULL),
  ('db02.example.org',    'physical', 'db02',    '{"cluster":"cluster-b","system":"db"}',    'host/db02',  'ok',     NULL, now() - interval '10 minutes', NULL),
  ('app01.example.org',   'vm',       'app01',   '{"cluster":"cluster-a","system":"app"}',   'vm/app01',   'ok',     NULL, now() - interval '10 minutes', NULL),
  ('app02.example.org',   'vm',       'app02',   '{"cluster":"cluster-b","system":"app"}',   'vm/app02',   'stale',  'No inventory refresh for 3 days', now() - interval '3 days', NULL),
  ('tools01.example.org', 'vm',       'tools01', '{"cluster":"cluster-b","system":"tools"}', 'vm/tools01', 'ok',     NULL, now() - interval '10 minutes', NULL),
  ('old01.example.org',   'vm',       'old01',   '{"cluster":"cluster-a","system":"web"}',   'vm/old01',   'ok',     NULL, now() - interval '4 days', now() - interval '3 days')
) AS h(key, kind, display_name, groups, ref, coverage, reason, observed, removed);

INSERT INTO security_fleet_host_scans (host_key, scanned_at)
SELECT key, now() - interval '20 minutes' FROM security_fleet_hosts
WHERE source = 'docs-example-source' AND removed_at IS NULL;

INSERT INTO security_fleet_images (image_id, repositories, scan, gap_reason, scanned_at, findings_scanned_at)
SELECT i.id, to_jsonb(ARRAY[v.repo]), v.scan, v.reason,
       CASE WHEN v.scan = 'scanned' THEN now() - interval '30 minutes' END,
       CASE WHEN v.scan = 'scanned' THEN now() - interval '30 minutes' END
FROM docs_images i JOIN (VALUES
  ('nginx',   'registry.example.org/web/nginx',     'scanned', NULL),
  ('db',      'registry.example.org/db/postgres',   'scanned', NULL),
  ('sidecar', 'registry.example.org/tools/sidecar', 'scanned', NULL),
  ('legacy',  'registry.example.org/tools/legacy-report', 'gap', 'No registry digest')
) AS v(name, repo, scan, reason) ON v.name = i.name;

INSERT INTO security_fleet_containers (host_key, name, image_id, image_ref, repo_digests, compose_project, compose_service)
SELECT c.host, c.name, i.id, c.ref, '[]'::jsonb, c.project, c.service
FROM (VALUES
  ('web01.example.org',   'web-nginx-1',    'nginx',   'registry.example.org/web/nginx:1.27',        'web',   'nginx'),
  ('web02.example.org',   'web-nginx-1',    'nginx',   'registry.example.org/web/nginx:1.27',        'web',   'nginx'),
  ('db01.example.org',    'db-postgres-1',  'db',      'registry.example.org/db/postgres:16.4',      'db',    'postgres'),
  ('db02.example.org',    'tools-sidecar-1','sidecar', 'registry.example.org/tools/sidecar:1.8',     'tools', 'sidecar'),
  ('app01.example.org',   'app-sidecar-1',  'sidecar', 'registry.example.org/tools/sidecar:1.8',     'app',   'sidecar'),
  ('app02.example.org',   'app-sidecar-1',  'sidecar', 'registry.example.org/tools/sidecar:1.8',     'app',   'sidecar'),
  ('tools01.example.org', 'report-1',       'legacy',  'registry.example.org/tools/legacy-report:0.9','tools', 'report')
) AS c(host, name, image, ref, project, service) JOIN docs_images i ON i.name = c.image;

INSERT INTO security_fleet_advisories (advisory_id, title, description) VALUES
  ('CVE-2099-1001', 'HTTP/2 request smuggling in nginx', 'Illustrative advisory. An nginx server with HTTP/2 enabled forwards a crafted request.'),
  ('CVE-2099-1002', 'Information disclosure in nginx logging', 'Illustrative advisory with medium severity.'),
  ('CVE-2099-1003', 'Out-of-bounds read in zlib', 'Illustrative advisory with low severity.'),
  ('CVE-2099-2001', 'Remote code execution in OpenSSL', 'Illustrative advisory. A crafted certificate triggers the fault only with a specific option.'),
  ('CVE-2099-3001', 'Heap overflow in curl', 'Illustrative advisory for a host package.'),
  ('CVE-2099-4001', 'Privilege escalation in PostgreSQL', 'Illustrative advisory for a database image.'),
  ('CVE-2099-4002', 'Memory leak in libpq', 'Illustrative advisory for a client library.'),
  ('CVE-2099-4003', 'Denial of service in PostgreSQL', 'Illustrative advisory with medium severity.'),
  ('CVE-2099-5001', 'Stack overflow in glibc', 'Illustrative advisory for a host package.'),
  ('CVE-2099-7001', 'Privilege escalation in sudo', 'Illustrative advisory. The fault needs a specific sudoers rule.');

INSERT INTO security_fleet_findings
  (subject_kind, subject_key, advisory_id, package, installed_version, fixed_version, severity, target, scanned_at)
SELECT f.kind, CASE WHEN f.kind = 'image' THEN i.id ELSE f.subject END, f.advisory, f.package, f.installed, f.fixed,
       f.severity, f.target, now() - interval '30 minutes'
FROM (VALUES
  ('image', 'nginx', 'CVE-2099-1001', 'nginx', '1.27.0', '1.27.3', 'CRITICAL', 'registry.example.org/web/nginx:1.27 (debian 12.7)'),
  ('image', 'nginx', 'CVE-2099-1002', 'nginx', '1.27.0', '1.27.3', 'MEDIUM',   'registry.example.org/web/nginx:1.27 (debian 12.7)'),
  ('image', 'nginx', 'CVE-2099-1003', 'zlib1g', '1:1.2.13', NULL,  'LOW',      'registry.example.org/web/nginx:1.27 (debian 12.7)'),
  ('host',  'web02.example.org', 'CVE-2099-2001', 'openssl', '3.0.15-1', '3.0.16-1', 'CRITICAL', 'debian'),
  ('host',  'web03.example.org', 'CVE-2099-3001', 'curl', '7.88.1-10', '7.88.1-11', 'CRITICAL', 'debian'),
  ('image', 'db', 'CVE-2099-4001', 'postgresql-16', '16.4', '16.6', 'HIGH',   'registry.example.org/db/postgres:16.4 (debian 12.7)'),
  ('image', 'db', 'CVE-2099-4002', 'libpq5', '16.4', '16.6', 'HIGH',   'registry.example.org/db/postgres:16.4 (debian 12.7)'),
  ('image', 'db', 'CVE-2099-4003', 'postgresql-16', '16.4', '16.5', 'MEDIUM', 'registry.example.org/db/postgres:16.4 (debian 12.7)'),
  ('host',  'app01.example.org', 'CVE-2099-5001', 'libc6', '2.36-9', '2.36-9+deb12u9', 'HIGH', 'debian'),
  ('host',  'db02.example.org', 'CVE-2099-7001', 'sudo', '1.9.13-2', '1.9.13-3', 'CRITICAL', 'debian')
) AS f(kind, subject, advisory, package, installed, fixed, severity, target)
LEFT JOIN docs_images i ON f.kind = 'image' AND i.name = f.subject;

-- Assessments: urgent, unconfirmed with a question, unrated CRITICAL, relevant, low, pending HIGH,
-- and an unconfirmed rating with an answer and an override.
INSERT INTO security_fleet_assessments
  (advisory_id, package, installed_version, status, rating, report, answers, override,
   evidence_fingerprint, rated_fingerprint, error)
VALUES
  ('CVE-2099-1001', 'nginx', '1.27.0', 'rated', 'urgent',
   '{"rationale":"The nginx configuration of the image enables HTTP/2 on the public listener. The vulnerable code path is reachable as deployed.",
     "recommended_action":"Deploy nginx 1.27.3 on web01 and web02. Disable HTTP/2 on the public listener until the update is live.",
     "affected_hosts":["web01.example.org","web02.example.org"],"questions":[]}'::jsonb,
   '[]'::jsonb, NULL, 'docs-fingerprint-1', 'docs-fingerprint-1', NULL),
  ('CVE-2099-2001', 'openssl', '3.0.15-1', 'rated', 'unconfirmed',
   '{"rationale":"OpenSSL 3.0.15 is affected. The fault needs a specific option that the evidence does not show for this host.",
     "recommended_action":"Update openssl to 3.0.16-1 on web02. Treat the host as critical until the option is confirmed absent.",
     "affected_hosts":["web02.example.org"],
     "questions":[{"question":"Does any service on web02 enable the affected OpenSSL option?","hosts":["web02.example.org"]}]}'::jsonb,
   '[]'::jsonb, NULL, 'docs-fingerprint-2', 'docs-fingerprint-2', NULL),
  ('CVE-2099-3001', 'curl', '7.88.1-10', 'queued', NULL, '{}'::jsonb, '[]'::jsonb, NULL, 'docs-fingerprint-3', NULL, NULL),
  ('CVE-2099-4001', 'postgresql-16', '16.4', 'rated', 'relevant',
   '{"rationale":"The server accepts connections only from the application network. The fault needs an authenticated user, so the impact is lower as deployed.",
     "recommended_action":"Plan an update to 16.6 in the next maintenance window.",
     "affected_hosts":["db01.example.org"],"questions":[]}'::jsonb,
   '[]'::jsonb, NULL, 'docs-fingerprint-4', 'docs-fingerprint-4', NULL),
  ('CVE-2099-4002', 'libpq5', '16.4', 'rated', 'low',
   '{"rationale":"The leak occurs only in the client library. The server image does not run a long-lived client process.",
     "recommended_action":"Update libpq5 with the next image rebuild.",
     "affected_hosts":["db01.example.org"],"questions":[]}'::jsonb,
   '[]'::jsonb, NULL, 'docs-fingerprint-5', 'docs-fingerprint-5', NULL),
  ('CVE-2099-5001', 'libc6', '2.36-9', 'queued', NULL, '{}'::jsonb, '[]'::jsonb, NULL, 'docs-fingerprint-6', NULL, NULL),
  ('CVE-2099-7001', 'sudo', '1.9.13-2', 'rated', 'unconfirmed',
   '{"rationale":"The sudo version is affected. The fault needs a specific sudoers rule that the evidence does not show.",
     "recommended_action":"Update sudo to 1.9.13-3 on db02.",
     "affected_hosts":["db02.example.org"],
     "questions":[{"question":"Does the sudoers configuration of db02 contain a rule with the affected option?","hosts":["db02.example.org"]}]}'::jsonb,
   '[{"question":"Does the sudoers configuration of db02 contain a rule with the affected option?","answer":"No. The sudoers files of db02 hold no rule with the option. A review on this date confirmed it.","by":"docs-role-screenshots","at":"2026-01-01T09:00:00+00:00"}]'::jsonb,
   '{"rating":"not_relevant","reason":"The answer to the question confirms that the affected sudoers option is absent.","by":"docs-role-screenshots","at":"2026-01-01T09:05:00+00:00"}'::jsonb,
   'docs-fingerprint-7', 'docs-fingerprint-7', NULL);

INSERT INTO security_fleet_assessment_events (assessment_id, status, detail, created_by)
SELECT a.id, e.status, e.detail::jsonb, 'docs-role-screenshots'
FROM security_fleet_assessments a JOIN (VALUES
  ('CVE-2099-7001', 'rated', '{"rating":"unconfirmed"}'),
  ('CVE-2099-7001', 'answered', '{"question":"Does the sudoers configuration of db02 contain a rule with the affected option?","answer":"No. The sudoers files of db02 hold no rule with the option."}'),
  ('CVE-2099-7001', 'override', '{"rating":"not_relevant","reason":"The answer to the question confirms that the affected sudoers option is absent."}'),
  ('CVE-2099-1001', 'rated', '{"rating":"urgent"}'),
  ('CVE-2099-2001', 'rated', '{"rating":"unconfirmed"}')
) AS e(advisory, status, detail) ON e.advisory = a.advisory_id
WHERE a.advisory_id LIKE 'CVE-2099-%';

-- Standing facts: a compose scope, a group scope, and an image scope with a typing error that
-- matches no host.
INSERT INTO security_fleet_notes
  (host_key, group_name, group_value, compose_project, compose_service, image, fact, created_by, updated_by)
VALUES
  (NULL, NULL, NULL, 'db', 'postgres', NULL,
   'The database publishes no port. Only the application containers on the same compose network connect to it.',
   'docs-role-screenshots', 'docs-role-screenshots'),
  (NULL, 'system', 'web', NULL, NULL, NULL,
   'The web hosts sit behind the edge proxy. Only ports 80 and 443 are reachable from outside the cluster.',
   'docs-role-screenshots', 'docs-role-screenshots'),
  (NULL, NULL, NULL, NULL, NULL, 'registry.example.org/tools/legacy-reports',
   'The report job runs once a night and reads only files from the internal share.',
   'docs-role-screenshots', 'docs-role-screenshots');

-- The security ingest team with its configuration repository. Run the documentation logos-agent with
-- LOGOS_AGENT_SECURITY_INGEST_TEAM_ID set to the ID of the team "Fleet intake" so that the fleet page
-- names the repository. The deploy key is a placeholder: nothing decrypts or clones it here.
INSERT INTO teams (
    name,
    default_cloud_rpm_limit, default_cloud_tpm_limit,
    default_local_rpm_limit, default_local_tpm_limit,
    default_monthly_budget_micro_cents, team_monthly_budget_micro_cents,
    show_on_public_stats, public_category, privacy_scope
)
SELECT 'Fleet intake', 0, 0, 0, 0, 0, 0, FALSE, 'Research', 'LOCAL'
WHERE NOT EXISTS (SELECT 1 FROM teams WHERE name = 'Fleet intake');

INSERT INTO team_repositories (team_id, repo_url, repo_slug, branch, automatic_workflow_analysis)
SELECT t.id, 'https://github.com/docs-example/fleet-config.git', 'docs-example/fleet-config', 'main', FALSE
FROM teams t
WHERE t.name = 'Fleet intake'
  AND NOT EXISTS (SELECT 1 FROM team_repositories tr WHERE tr.team_id = t.id);

INSERT INTO team_repository_credentials (team_repository_id, encrypted_private_key)
SELECT tr.id, 'docs-placeholder-not-a-key'
FROM team_repositories tr JOIN teams t ON t.id = tr.team_id
WHERE t.name = 'Fleet intake'
  AND NOT EXISTS (SELECT 1 FROM team_repository_credentials c WHERE c.team_repository_id = tr.id);

COMMIT;
