package inference

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

// Queue tiers equal the queue buckets of the worker registry: background 1, high priority 5, critical 10.
const (
	tierBackground = 1
	tierHigh       = 5
	tierCritical   = 10
)

// Ranks of a caller inside one tier, highest first: a production key, a test key, then the role of the key owner,
// then service keys and unknown roles. A local batch line trails every other caller.
const (
	productionRank   = 7
	testRank         = 6
	logosAdminRank   = 5
	appAdminRank     = 4
	appDeveloperRank = 3
	serviceRank      = 1
	batchRank        = -1
	// A team without a priority queues as Normal.
	defaultTeamPriority = 5
)

var workflowTagPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// sloTier maps the confirmed SLO of a workflow step to its queue tier. Anything else runs in the background.
func sloTier(slo string) int {
	switch slo {
	case "ux-critical":
		return tierCritical
	case "ux-high-prio":
		return tierHigh
	}
	return tierBackground
}

// workflowTag returns the trimmed workflow tag of a request, or "" if it is absent, blank or unsafe. The
// X-Logos-Workflow-Tag header wins over Logos-Workflow-Tag unless it is blank or unsafe.
func workflowTag(h http.Header) string {
	for _, name := range []string{"X-Logos-Workflow-Tag", "Logos-Workflow-Tag"} {
		for _, value := range h.Values(name) {
			if tag := strings.TrimSpace(value); workflowTagPattern.MatchString(tag) {
				return tag
			}
		}
	}
	return ""
}

// callerRank orders callers inside one tier. The environment type of the key decides (production 7, test 6); a
// key without a type falls back to its free-text environment, every other key ranks by the role of its owner.
func callerRank(c identity.Caller) int {
	if c.BatchLine {
		return batchRank
	}
	kind := strings.ToLower(strings.TrimSpace(c.EnvironmentType))
	if kind == "" {
		kind = strings.ToLower(strings.TrimSpace(c.Environment))
	}
	switch kind {
	case "production", "prod":
		return productionRank
	case "test", "testing":
		return testRank
	}
	switch strings.ToLower(strings.TrimSpace(c.Role)) {
	case "logos_admin":
		return logosAdminRank
	case "app_admin":
		return appAdminRank
	case "app_developer":
		return appDeveloperRank
	}
	return serviceRank
}

// sloAttribution records which confirmed workflow step a request was attributed to. The zero value means none.
type sloAttribution struct {
	tag            string
	workflow, step int64
	slo            string
	tier           int
	attributed     bool
}

// resolveSLO reads the workflow tag of a request and finds the confirmed step of the team for it. A request
// without a team, a valid tag or a confirmed step runs in the background tier, and so does one whose lookup fails.
func resolveSLO(ctx context.Context, db *sql.DB, c identity.Caller, h http.Header) sloAttribution {
	background := sloAttribution{tier: tierBackground}
	if c.BatchLine || c.Team == nil || db == nil {
		return background
	}
	tag := workflowTag(h)
	if tag == "" {
		return background
	}
	var step, workflow int64
	var slo string
	err := db.QueryRowContext(ctx, `SELECT id,workflow_id,confirmed_slo FROM ai_workflow_steps
 WHERE team_id=$1 AND tag=$2 AND confirmed_slo IS NOT NULL`, *c.Team, tag).Scan(&step, &workflow, &slo)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		sloLog.report("unmatched", *c.Team, tag, nil)
		return background
	case err != nil:
		sloLog.report("lookup-failed", *c.Team, tag, err)
		return background
	}
	return sloAttribution{tag: tag, workflow: workflow, step: step, slo: slo, tier: sloTier(slo), attributed: true}
}

// queuePriority orders a request in the worker queue: its SLO tier first, then the rank of the caller, then the
// priority of the team.
func queuePriority(c identity.Caller, slo sloAttribution) worker.QueuePriority {
	tier := slo.tier
	if tier == 0 || c.BatchLine {
		tier = tierBackground
	}
	team := c.TeamPriority
	if team == 0 {
		team = defaultTeamPriority
	}
	return worker.QueuePriority{Value: tier, Role: callerRank(c), Team: team}
}

// teamPrivacy is the privacy ceiling of the team of a key. The provider grants of the team already hold the
// same limit; the ceiling keeps the classifier from ranking models the team cannot reach. A team scope this
// service does not know gets the strictest ceiling, and a key without a team the default ceiling.
func teamPrivacy(c identity.Caller) string {
	if c.Team == nil {
		return "CLOUD_NOT_IN_EU_BY_US_PROVIDER"
	}
	switch c.PrivacyScope {
	case "WORLDWIDE":
		return "THIRD_PARTY_HARDWARE"
	case "EU":
		return "CLOUD_IN_EU_BY_US_PROVIDER"
	}
	return "LOCAL"
}

// Requests whose tag matches no step are logged per team and kind, never per tag: the tag is chosen by the
// caller, so keying on it would let made-up tags flood the log. A team that keeps hitting the same condition is
// reported again after each interval, with the number of requests in between.
var sloLog = &rateLimitedLog{state: map[sloLogKey]sloLogState{}}

const sloLogInterval = time.Minute

type sloLogKey struct {
	kind string
	team int
}

type sloLogState struct {
	last       time.Time
	suppressed int
}

type rateLimitedLog struct {
	mu    sync.Mutex
	state map[sloLogKey]sloLogState
}

func (l *rateLimitedLog) report(kind string, team int, tag string, err error) {
	now := time.Now()
	key := sloLogKey{kind, team}
	l.mu.Lock()
	st, seen := l.state[key]
	if seen && now.Sub(st.last) < sloLogInterval {
		st.suppressed++
		l.state[key] = st
		l.mu.Unlock()
		return
	}
	l.state[key] = sloLogState{last: now}
	l.mu.Unlock()
	if err != nil {
		log.Printf("workflow step lookup failed for team %d and tag %q; the request runs in the background tier (%d more since the last report): %v", team, tag, st.suppressed, err)
		return
	}
	log.Printf("workflow tag %q of team %d matches no confirmed workflow step; the request runs in the background tier (%d more since the last report)", tag, team, st.suppressed)
}
