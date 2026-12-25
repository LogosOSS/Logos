package main

// All statements target the security schema maintained by the webservice.

const secPresent = `
    live_images AS (
        SELECT DISTINCT c.image_id FROM security_fleet_containers c
        JOIN security_fleet_hosts h ON h.key = c.host_key
        WHERE h.removed_at IS NULL
    ),
    present AS (
        SELECT f.* FROM security_fleet_findings f
        JOIN live_images l ON f.subject_kind = 'image' AND f.subject_key = l.image_id
        UNION ALL
        SELECT f.* FROM security_fleet_findings f
        JOIN security_fleet_hosts h ON f.subject_kind = 'host' AND f.subject_key = h.key AND h.removed_at IS NULL
    ),
    pairs AS (
        SELECT advisory_id, package, installed_version,
               max(array_position(ARRAY['UNKNOWN', 'LOW', 'MEDIUM', 'HIGH', 'CRITICAL'], severity)) AS rank
        FROM present GROUP BY advisory_id, package, installed_version
    )`

const secTracked = `
    tracked AS (
        SELECT p.advisory_id, p.package, p.installed_version, p.rank,
               COALESCE(i.known_exploited, false) AS known_exploited,
               (COALESCE(i.known_exploited, false) OR p.rank = ANY(:assess_ranks)) AS assessed,
               a.id, a.status, a.rating, a.override, a.report, a.answers, a.session_id, a.created_at,
               a.updated_at, a.rated_fingerprint, a.evidence_fingerprint
        FROM pairs p
        LEFT JOIN security_incidents i ON i.advisory_id = p.advisory_id
        LEFT JOIN security_fleet_assessments a ON a.advisory_id = p.advisory_id AND a.package = p.package
            AND a.installed_version = p.installed_version
        WHERE a.id IS NOT NULL OR COALESCE(i.known_exploited, false) OR p.rank = ANY(:assess_ranks)
    )`

const secHostColumns = `h.key, h.display_name, h.kind, h.groups, h.inventory_ref, h.coverage, h.coverage_reason,
    h.facts->'os' AS os, h.facts->>'kernel' AS kernel, h.facts->'docker' AS docker,
    (jsonb_typeof(h.facts->'packages') = 'object' AND h.facts->'packages' <> '{}'::jsonb) AS has_packages,
    s.scanned_at AS packages_scanned_at, h.observed_at, h.removed_at, h.updated_at`

const secContainerColumns = `c.host_key, c.name, c.image_id, c.image_ref, c.repo_digests, c.compose_project,
    c.compose_service, i.scan, i.gap_reason, i.repositories, i.scanned_at, i.findings_scanned_at, i.repository_id`

const sqlRecordAssessmentEvent = `INSERT INTO security_assessment_events (assessment_id, status, detail, created_by)
                VALUES (:id, :status, CAST(:detail AS jsonb), :by)`

const sqlEnrollRepository = `INSERT INTO security_repositories (repo_slug, branch, verification_command, created_by)
VALUES (:repo_slug, :branch, :verification_command, :by) ON CONFLICT (repo_slug) DO NOTHING RETURNING *`

const sqlUpsertIncident = `INSERT INTO security_incidents
    (advisory_id, title, severity, known_exploited, source_url, summary, importance,
     upstream_repositories, source_data, created_by, manual_override)
VALUES (:advisory_id, :title, :severity, :known_exploited, :source_url, :summary, :importance,
        CAST(:upstream_repositories AS jsonb), CAST(:source_data AS jsonb), :by, :manual)
ON CONFLICT (advisory_id) DO UPDATE SET
    title = EXCLUDED.title, severity = EXCLUDED.severity,
    known_exploited = security_incidents.known_exploited OR EXCLUDED.known_exploited,
    source_url = EXCLUDED.source_url,
    summary = EXCLUDED.summary, importance = EXCLUDED.importance,
    upstream_repositories = EXCLUDED.upstream_repositories,
    source_data = security_incidents.source_data || EXCLUDED.source_data,
    manual_override = security_incidents.manual_override OR EXCLUDED.manual_override,
    revision = security_incidents.revision + 1, updated_at = now()
WHERE (EXCLUDED.manual_override OR
       (NOT security_incidents.manual_override AND security_incidents.created_by = EXCLUDED.created_by))
  AND (security_incidents.summary, security_incidents.source_data,
       security_incidents.upstream_repositories, security_incidents.severity,
       security_incidents.known_exploited, security_incidents.importance, security_incidents.title,
       security_incidents.source_url, security_incidents.manual_override)
      IS DISTINCT FROM (EXCLUDED.summary, security_incidents.source_data || EXCLUDED.source_data,
                        EXCLUDED.upstream_repositories, EXCLUDED.severity,
                        security_incidents.known_exploited OR EXCLUDED.known_exploited,
                        EXCLUDED.importance, EXCLUDED.title, EXCLUDED.source_url,
                        security_incidents.manual_override OR EXCLUDED.manual_override)
RETURNING *`

const sqlEnrichIncident = `UPDATE security_incidents SET
    known_exploited=known_exploited OR :known_exploited,
    source_data=source_data || CAST(:source_data AS jsonb),
    revision=revision+1, updated_at=now()
WHERE advisory_id=:advisory_id AND
    (known_exploited, source_data) IS DISTINCT FROM
    (known_exploited OR :known_exploited, source_data || CAST(:source_data AS jsonb))
RETURNING *`

const sqlFindIncident = `SELECT * FROM security_incidents WHERE advisory_id=:advisory_id`

const sqlIncidentHistory = `SELECT * FROM security_assessment_events WHERE assessment_id=:id ORDER BY id DESC LIMIT 100`

const sqlLockAssessment = `SELECT a.*, s.status AS session_status FROM security_assessments a
LEFT JOIN agent_sessions s ON s.id=a.session_id WHERE a.id=:id FOR UPDATE OF a`

const sqlLockIncidentRevision = `SELECT revision FROM security_incidents WHERE id=:id FOR SHARE`

const sqlUpdateAssessmentState = `UPDATE security_assessments SET status=:status, next_check_at=now(),
            revision=:revision, error=NULL, updated_at=now() WHERE id=:id`

const sqlCreateSource = `INSERT INTO security_fleet_sources (source) VALUES (:source) ON CONFLICT DO NOTHING`

const sqlLockSource = `SELECT last_observed_at FROM security_fleet_sources WHERE source = :source FOR UPDATE`

const sqlLockInventoryHosts = `SELECT key, source, kind, display_name, groups, inventory_ref, coverage, coverage_reason,
                                   facts, removed_at FROM security_fleet_hosts WHERE key = ANY(:keys)
                            ORDER BY key FOR UPDATE`

const sqlSelectInventoryContainers = `SELECT host_key, name, image_id, image_ref, repo_digests, compose_project, compose_service,published_ports,networks
                            FROM security_fleet_containers WHERE host_key = ANY(:keys)`

const sqlSaveInventoryHost = `INSERT INTO security_fleet_hosts (key, source, kind, display_name, groups, inventory_ref,
                            coverage, coverage_reason, facts, observed_at, removed_at, updated_at)
                        VALUES (:key, :source, :kind, :display_name, CAST(:groups AS jsonb), :inventory_ref,
                            :coverage, :coverage_reason, CAST(:facts AS jsonb), :observed_at, NULL, now())
                        ON CONFLICT (key) DO UPDATE SET source = EXCLUDED.source, kind = EXCLUDED.kind,
                            display_name = EXCLUDED.display_name, groups = EXCLUDED.groups,
                            inventory_ref = EXCLUDED.inventory_ref, coverage = EXCLUDED.coverage,
                            coverage_reason = EXCLUDED.coverage_reason, facts = EXCLUDED.facts,
                            observed_at = EXCLUDED.observed_at, removed_at = NULL,
                            updated_at = CASE WHEN :changed THEN now() ELSE security_fleet_hosts.updated_at END`

const sqlClearContainers = `DELETE FROM security_fleet_containers WHERE host_key = :key`

const sqlSaveContainer = `INSERT INTO security_fleet_containers (host_key, name, image_id, image_ref, repo_digests,
                                compose_project, compose_service,published_ports,networks)
                            VALUES (:host_key, :name, :image_id, :image_ref, CAST(:repo_digests AS jsonb),
                                :compose_project, :compose_service,CAST(:published_ports AS jsonb),CAST(:networks AS jsonb))`

const sqlRemoveMissingHosts = `UPDATE security_fleet_hosts SET removed_at = now(), updated_at = now()
                            WHERE source = :source AND removed_at IS NULL AND NOT (key = ANY(:keys))`

const sqlSaveInventoryImage = `INSERT INTO security_fleet_images (image_id, repositories, scan, gap_reason, scanned_at)
                        VALUES (:image_id, CAST(:repositories AS jsonb), :scan, :gap_reason, :scanned_at)
                        ON CONFLICT (image_id) DO UPDATE SET repositories = EXCLUDED.repositories,
                            scan = EXCLUDED.scan, gap_reason = EXCLUDED.gap_reason, scanned_at = EXCLUDED.scanned_at`

const sqlTouchUsedImages = `INSERT INTO security_fleet_images (image_id, scan, last_used_at)
                        SELECT image_id, 'gap', :at FROM unnest(CAST(:ids AS text[])) AS image_id
                        ON CONFLICT (image_id) DO UPDATE SET last_used_at =
                            GREATEST(security_fleet_images.last_used_at, EXCLUDED.last_used_at)`

const sqlUpdateSource = `UPDATE security_fleet_sources SET last_observed_at = :at,
                        last_complete_at = CASE WHEN :complete THEN :at ELSE last_complete_at END
                    WHERE source = :source`

const sqlCreateScanImage = `INSERT INTO security_fleet_images (image_id, scan, scanned_at)
                        VALUES (:key, 'scanned', :at) ON CONFLICT (image_id) DO NOTHING`

const sqlLockImageScan = `SELECT findings_scanned_at FROM security_fleet_images WHERE image_id = :key FOR UPDATE`

const sqlCreateHostScan = `INSERT INTO security_fleet_host_scans (host_key) VALUES (:key) ON CONFLICT DO NOTHING`

const sqlLockHostScan = `SELECT scanned_at FROM security_fleet_host_scans WHERE host_key = :key FOR UPDATE`

const sqlLinkScanImage = `UPDATE security_fleet_images SET repository_id = :repo WHERE image_id = :key`

const sqlClearFindings = `DELETE FROM security_fleet_findings WHERE subject_kind = :kind AND subject_key = :key`

const sqlSaveFinding = `INSERT INTO security_fleet_findings (subject_kind, subject_key, advisory_id, package,
                            installed_version, fixed_version, severity, target, scanned_at)
                        VALUES (:kind, :key, :advisory, :package, :installed, :fixed, :severity, :target, :at)`

const sqlSaveAdvisory = `INSERT INTO security_fleet_advisories (advisory_id, title, description)
                        VALUES (:id, :title, :description)
                        ON CONFLICT (advisory_id) DO UPDATE SET title = EXCLUDED.title,
                            description = EXCLUDED.description, updated_at = now()`

const sqlMarkImageScan = `UPDATE security_fleet_images SET findings_scanned_at = :at,
                            repository_id = COALESCE(:repo, repository_id) WHERE image_id = :key`

const sqlMarkHostScan = `UPDATE security_fleet_host_scans SET scanned_at = :at WHERE host_key = :key`

const sqlLockFleetAssessment = `SELECT id, report FROM security_fleet_assessments WHERE id = :id FOR UPDATE`

const sqlRecordAnswer = `UPDATE security_fleet_assessments SET answers = answers || CAST(:entry AS jsonb),
                        updated_at = now() WHERE id = :id`

const sqlRecordFleetEvent = `INSERT INTO security_fleet_assessment_events (assessment_id, status, detail, created_by, created_at)
                    VALUES (:id, :status, CAST(:detail AS jsonb), :by, COALESCE(:at, now()))`

const sqlLockOverride = `SELECT id, advisory_id, package, installed_version, status, evidence_fingerprint
                            FROM security_fleet_assessments WHERE id = :id FOR UPDATE`

const sqlSaveOverride = `UPDATE security_fleet_assessments SET override = CAST(:override AS jsonb),
                        evidence_fingerprint = :fp, status = CASE WHEN :requeue THEN 'queued' ELSE status END,
                        updated_at = now()
                    WHERE id = :id`

const sqlLockExistingOverride = `SELECT override FROM security_fleet_assessments WHERE id = :id FOR UPDATE`

const sqlRemoveOverride = `UPDATE security_fleet_assessments SET override = NULL, updated_at = now() WHERE id = :id`

const sqlFleetHistory = `SELECT * FROM security_fleet_assessment_events WHERE assessment_id = :id ORDER BY id DESC LIMIT 100`

const sqlHasAssessment = `SELECT id FROM security_fleet_assessments WHERE id = :id`

const sqlFindSubjects = `WITH ` + secPresent + `
                        SELECT p.subject_kind, p.subject_key, p.advisory_id, p.package, p.installed_version,
                               p.target, p.fixed_version, p.severity
                        FROM present p JOIN unnest(CAST(:advisories AS text[]), CAST(:packages AS text[]), CAST(:versions AS text[]))
            AS w(advisory_id, package, installed_version) ON w.advisory_id = p.advisory_id AND w.package = p.package
                            AND w.installed_version = p.installed_version`

const sqlFindImageHosts = `SELECT c.image_id, c.name, c.image_ref, c.compose_project, c.compose_service,c.published_ports,c.networks,
                                h.key, h.kind, h.groups, h.facts->'os'->>'id' AS os_id,
    h.facts->'os'->>'version_id' AS os_version_id, h.facts->>'kernel' AS kernel,h.facts->'firewall' AS firewall
                         FROM security_fleet_containers c
                         JOIN security_fleet_hosts h ON h.key = c.host_key AND h.removed_at IS NULL
                         WHERE c.image_id = ANY(:images)`

const sqlFindHostFacts = `SELECT h.key, h.kind, h.groups, h.facts->'os'->>'id' AS os_id,
    h.facts->'os'->>'version_id' AS os_version_id, h.facts->>'kernel' AS kernel,h.facts->'firewall' AS firewall FROM security_fleet_hosts h WHERE h.key = ANY(:hosts)`

const sqlFindExploited = `SELECT advisory_id FROM security_incidents WHERE known_exploited AND advisory_id = ANY(:ids)`

const sqlFindAdvisories = `SELECT advisory_id, title, description FROM security_fleet_advisories
                        WHERE advisory_id = ANY(:ids)`

const sqlFindAnswers = `SELECT answers FROM security_fleet_assessments
                    WHERE advisory_id = :a AND package = :p AND installed_version = :v`

const sqlTrackedPairs = `WITH ` + secPresent + `, ` + secTracked + ` SELECT advisory_id, package, installed_version, id FROM tracked`

const sqlCreatePairs = `INSERT INTO security_fleet_assessments (advisory_id, package, installed_version)
                        VALUES (:a, :p, :v) ON CONFLICT DO NOTHING`

const sqlLockPairs = `SELECT a.id, a.advisory_id, a.package, a.installed_version, a.status, a.override,
                                   a.answers, a.evidence_fingerprint, a.rated_fingerprint, a.session_id
                            FROM security_fleet_assessments a JOIN unnest(CAST(:advisories AS text[]), CAST(:packages AS text[]), CAST(:versions AS text[]))
            AS w(advisory_id, package, installed_version)
                                ON w.advisory_id = a.advisory_id AND w.package = a.package
                                AND w.installed_version = a.installed_version
                            ORDER BY a.id FOR UPDATE OF a`

const sqlUpgradeFingerprint = `UPDATE security_fleet_assessments SET evidence_fingerprint = :fp,
    rated_fingerprint = CASE WHEN rated_fingerprint = evidence_fingerprint THEN :fp ELSE rated_fingerprint END,
    claimed_fingerprint = CASE WHEN claimed_fingerprint = evidence_fingerprint THEN :fp ELSE claimed_fingerprint END
    WHERE id = :id`

const sqlRequeueOverride = `UPDATE security_fleet_assessments SET evidence_fingerprint = :fp, override = NULL,
                            updated_at = now() WHERE id = :id`

const sqlRequeueChanged = `UPDATE security_fleet_assessments SET evidence_fingerprint = :fp, status = 'queued',
                            override = NULL, updated_at = now() WHERE id = :id`

const sqlRequeueExpired = `UPDATE security_fleet_assessments SET status = 'queued', updated_at = now() WHERE id = :id`

const sqlLockExpiredHosts = `SELECT key FROM security_fleet_hosts WHERE removed_at < :cutoff ORDER BY key FOR UPDATE`

const sqlDeleteHostFindings = `DELETE FROM security_fleet_findings WHERE subject_kind = 'host' AND subject_key = ANY(:keys)`

const sqlDeleteHostScans = `DELETE FROM security_fleet_host_scans WHERE host_key = ANY(:keys)`

const sqlDeleteExpiredHosts = `DELETE FROM security_fleet_hosts WHERE key = ANY(:keys)`

const sqlLockExpiredAssessments = `WITH ` + secPresent + `,
                            marks AS (
                                SELECT DISTINCT ON (assessment_id) assessment_id, status, created_at
                                FROM security_fleet_assessment_events WHERE status IN ('absent', 'present')
                                ORDER BY assessment_id, id DESC
                            )
                            SELECT a.id, a.status, p.advisory_id IS NOT NULL AS present, m.status AS mark,
                                   m.created_at AS marked_at
                            FROM security_fleet_assessments a
                            LEFT JOIN pairs p ON p.advisory_id = a.advisory_id AND p.package = a.package
                                AND p.installed_version = a.installed_version
                            LEFT JOIN marks m ON m.assessment_id = a.id`

const sqlDeleteExpiredAssessments = `DELETE FROM security_fleet_assessments WHERE id = ANY(:ids)`

const sqlFleetPairs = `WITH ` + secPresent + `, ` + secTracked + `,
    subjects AS (
        SELECT advisory_id, package, installed_version,
               array_agg(DISTINCT subject_key) FILTER (WHERE subject_kind = 'image') AS images,
               array_agg(DISTINCT subject_key) FILTER (WHERE subject_kind = 'host') AS hosts
        FROM present GROUP BY advisory_id, package, installed_version
    )
    SELECT t.*, s.images, s.hosts FROM tracked t
    JOIN subjects s ON s.advisory_id = t.advisory_id AND s.package = t.package
        AND s.installed_version = t.installed_version`

const sqlFleetContainers = `SELECT ` + secContainerColumns + ` FROM security_fleet_containers c
            JOIN security_fleet_hosts h ON h.key = c.host_key AND h.removed_at IS NULL
            LEFT JOIN security_fleet_images i ON i.image_id = c.image_id
            ORDER BY c.host_key, c.name`

const sqlFleetHosts = `SELECT ` + secHostColumns + ` FROM security_fleet_hosts h
            LEFT JOIN security_fleet_host_scans s ON s.host_key = h.key WHERE h.removed_at IS NULL`

const sqlRemovedHosts = `SELECT key, display_name, kind, groups, removed_at FROM security_fleet_hosts
                WHERE removed_at >= now() - interval '30 days' ORDER BY key`

const sqlDetailHost = `SELECT ` + secHostColumns + ` FROM security_fleet_hosts h
                LEFT JOIN security_fleet_host_scans s ON s.host_key = h.key WHERE h.key = :key`

const sqlDetailContainers = `SELECT ` + secContainerColumns + ` FROM security_fleet_containers c
                LEFT JOIN security_fleet_images i ON i.image_id = c.image_id
                WHERE c.host_key = :key ORDER BY c.name`

const sqlDetailFindings = `SELECT f.subject_kind, f.subject_key, f.advisory_id, f.package, f.installed_version,
                       f.fixed_version, f.severity, f.target, f.scanned_at, a.title,
                       COALESCE(i.known_exploited, false) AS known_exploited
                FROM (SELECT f.* FROM security_fleet_findings f
                 WHERE (f.subject_kind = 'host' AND f.subject_key = :key)
                    OR (f.subject_kind = 'image'
                        AND f.subject_key IN (SELECT image_id FROM security_fleet_containers WHERE host_key = :key))) f
                LEFT JOIN security_fleet_advisories a ON a.advisory_id = f.advisory_id
                LEFT JOIN security_incidents i ON i.advisory_id = f.advisory_id`

const sqlDetailPairs = `WITH ` + secPresent + `, ` + secTracked + `, own AS (SELECT f.* FROM security_fleet_findings f
                 WHERE (f.subject_kind = 'host' AND f.subject_key = :key)
                    OR (f.subject_kind = 'image'
                        AND f.subject_key IN (SELECT image_id FROM security_fleet_containers WHERE host_key = :key)))
                SELECT t.* FROM tracked t WHERE EXISTS (
                    SELECT 1 FROM own o WHERE o.advisory_id = t.advisory_id AND o.package = t.package
                        AND o.installed_version = t.installed_version)`

const sqlCheckRepository = `SELECT id FROM security_repositories WHERE id=:id`

const sqlSaveScanObservation = `INSERT INTO security_scan_observations
    (incident_id, repository_id, image_digest, scanned_at, findings, created_by)
VALUES (:incident, :repo, :digest, :scanned, CAST(:findings AS jsonb), :by)
ON CONFLICT (incident_id, repository_id, image_digest) DO UPDATE SET
    scanned_at=EXCLUDED.scanned_at, findings=EXCLUDED.findings, created_by=EXCLUDED.created_by
WHERE security_scan_observations.scanned_at < EXCLUDED.scanned_at
RETURNING id`

const sqlAdvanceIncidentRevision = `UPDATE security_incidents SET revision=revision+1, updated_at=now() WHERE id=:id`

const sqlAddExploitationEvidence = `UPDATE security_incidents SET known_exploited=true,
    source_data=source_data || CAST(:evidence AS jsonb),
    revision=revision+1, updated_at=now()
WHERE id=:id AND (NOT known_exploited OR source_data->'cisa' IS DISTINCT FROM CAST(:item AS jsonb))`

const sqlGetFeedCursor = `SELECT * FROM security_feed_state WHERE name=:name`

const sqlStageFeedCursor = `INSERT INTO security_feed_state (name, retry_since) VALUES (:name, :since)
ON CONFLICT (name) DO UPDATE SET
    retry_since=COALESCE(security_feed_state.retry_since, EXCLUDED.retry_since)
RETURNING retry_since`

const sqlFinishFeed = `INSERT INTO security_feed_state (name, last_success, error) VALUES (:name, :success, :error)
ON CONFLICT (name) DO UPDATE SET
    last_success=COALESCE(EXCLUDED.last_success, security_feed_state.last_success),
    error=EXCLUDED.error,
    retry_since=CASE WHEN EXCLUDED.last_success IS NOT NULL
                          AND security_feed_state.retry_since=:since THEN NULL
                     ELSE security_feed_state.retry_since END`

const sqlEnsureAssessments = `INSERT INTO security_assessments (incident_id, repository_id)
SELECT i.id, r.id FROM security_incidents i CROSS JOIN security_repositories r
ON CONFLICT (incident_id, repository_id) DO NOTHING`

const sqlDueAssessments = `SELECT a.*, r.repo_slug, r.branch, r.verification_command, i.revision AS incident_revision,
       row_to_json(i) AS incident,
       (SELECT COALESCE(jsonb_agg(observation), '[]'::jsonb) FROM (
           SELECT image_digest, scanned_at, findings FROM security_scan_observations
           WHERE incident_id=a.incident_id AND repository_id=a.repository_id
           ORDER BY scanned_at DESC LIMIT 10
       ) observation) AS scans
FROM security_assessments a JOIN security_repositories r ON r.id=a.repository_id
JOIN security_incidents i ON i.id=a.incident_id
WHERE a.status NOT IN ('analyzing', 'remediating', 'pr_open', 'awaiting_deployment')
  AND ((a.status NOT IN ('resolved', 'failed') AND a.next_check_at <= now())
       OR a.revision < i.revision)
ORDER BY a.next_check_at, a.id LIMIT 20`

const sqlClaimAssessment = `SELECT * FROM security_assessments WHERE id=:id FOR UPDATE`

const sqlReadRevision = `SELECT revision FROM security_incidents WHERE id=:id FOR SHARE`

const sqlAllocateSessionId = `SELECT nextval('agent_sessions_id_seq')`

const sqlMakeWorkspace = `INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by, ephemeral)
VALUES (:name, :branch, :volume, 'LogosOSSAgent (security)', true) RETURNING id`

const sqlMakeAssessmentSession = `INSERT INTO agent_sessions (id, workspace_id, task, status, created_by,
    open_pull_request, deploy_to_dev, screenshot_paths, no_push, trigger_kind,
    trigger_ref, priority, priority_reason, repo_url, repo_slug, verification_command)
VALUES (:session, :workspace, :task, 'queued', 'LogosOSSAgent (security)',
    :fix, false, '[]', :no_push, :kind, :ref, 90, 'Important security incident',
    :url, :slug, :verification_command)`

const sqlAssignSession = `UPDATE security_assessments SET status=:status, session_id=:session, revision=:revision,
    error=NULL, updated_at=now() WHERE id=:id`

const sqlCompletedAssessments = `SELECT a.*, s.status AS session_status, s.error AS session_error, s.pr_url AS session_pr_url, s.worker_id,
       r.repo_slug FROM security_assessments a
LEFT JOIN agent_sessions s ON s.id=a.session_id
JOIN security_repositories r ON r.id=a.repository_id
WHERE a.status IN ('analyzing', 'remediating', 'pr_open') AND a.id > :after_id
ORDER BY a.id LIMIT 100`

const sqlFinishAssessment = `UPDATE security_assessments SET status=:status, report=CAST(:report AS jsonb), pr_url=:pr,
    error=:error, next_check_at=:next_check, updated_at=now()
WHERE id=:id AND status=:previous AND session_id IS NOT DISTINCT FROM :session
RETURNING id`

const sqlSyncFleetPriority = `UPDATE agent_sessions SET priority=:priority, priority_reason=:reason
    WHERE id=ANY(:ids) AND trigger_kind='security-fleet' AND status='queued'
      AND priority=:previous AND priority_reason=:previous_reason`

const sqlDueFleetBatches = `WITH ` + secPresent + `,
                firsts AS (
                    SELECT DISTINCT ON (a.id) a.id, p.subject_kind, p.subject_key, a.status,
                           bool_or(p.severity = 'CRITICAL') OVER (PARTITION BY a.id) AS critical
                    FROM security_fleet_assessments a
                    JOIN present p ON p.advisory_id = a.advisory_id AND p.package = a.package
                        AND p.installed_version = a.installed_version
                    WHERE (a.status = 'queued' OR (a.status = 'failed' AND a.updated_at < now() - interval '6 hours'))
                    ORDER BY a.id, p.subject_kind = 'image' DESC, p.subject_key
                )
                SELECT id, subject_kind, subject_key, status, critical FROM firsts
                ORDER BY critical DESC, subject_kind = 'image' DESC, subject_key, id`

const sqlClaimBatch = `SELECT a.id, a.advisory_id, a.package, a.installed_version, a.answers
                            FROM security_fleet_assessments a WHERE a.id = ANY(:ids) AND (a.status = 'queued' OR (a.status = 'failed' AND a.updated_at < now() - interval '6 hours'))
                            ORDER BY a.id FOR UPDATE SKIP LOCKED`

const sqlFleetBatchRepo = `SELECT r.repo_slug, r.branch, r.verification_command
                                FROM security_fleet_images i JOIN security_repositories r ON r.id = i.repository_id
                                WHERE i.image_id = :image`

const sqlFailBatch = `UPDATE security_fleet_assessments SET status = 'failed', error = :error, updated_at = now()
                        WHERE id = ANY(:ids)`

const sqlAllocateFleetSession = `SELECT nextval('agent_sessions_id_seq')`

const sqlMakeFleetWorkspace = `INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by, ephemeral)
                        VALUES (:name, :branch, :volume, :by, true) RETURNING id`

const sqlMakeFleetSession = `INSERT INTO agent_sessions (id, workspace_id, task, status, created_by,
                        open_pull_request, deploy_to_dev, screenshot_paths, no_push, trigger_kind,
                        trigger_ref, priority, priority_reason, repo_url, repo_slug, verification_command, team_repository_id)
                    VALUES (:session, :workspace, :task, 'queued', :by, false, false, '[]', true, :kind,
                        :ref, :priority, :reason, :url, :slug, :verification_command, :team_repo)`

const sqlAssignFleetSession = `UPDATE security_fleet_assessments SET status = 'analyzing', session_id = :session,
                        claimed_fingerprint = :fp, claimed_hosts = CAST(:hosts AS jsonb), error = NULL,
                        updated_at = now()
                    WHERE id = :id`

const sqlCompletedFleetSessions = `SELECT DISTINCT a.session_id, s.status AS session_status, s.error AS session_error,
       s.repo_url, s.worker_id
FROM security_fleet_assessments a LEFT JOIN agent_sessions s ON s.id = a.session_id
WHERE a.status = 'analyzing' ORDER BY a.session_id NULLS FIRST`

const sqlRateItem = `UPDATE security_fleet_assessments SET status = 'rated', rating = :rating,
                                report = CAST(:report AS jsonb), rated_fingerprint = claimed_fingerprint,
                                error = NULL, updated_at = now()
                            WHERE id = :id AND status = 'analyzing' AND session_id IS NOT DISTINCT FROM CAST(:session AS bigint) RETURNING id`

const sqlFailItem = `UPDATE security_fleet_assessments SET status = 'failed', error = :error,
                                updated_at = now()
                            WHERE id = :id AND status = 'analyzing' AND session_id IS NOT DISTINCT FROM CAST(:session AS bigint) RETURNING id`
