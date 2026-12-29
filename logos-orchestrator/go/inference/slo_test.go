package inference

import (
	"net/http"
	"testing"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

func TestWorkflowTagHeader(t *testing.T) {
	long := make([]byte, 129)
	for i := range long {
		long[i] = 'a'
	}
	for _, tc := range []struct {
		name   string
		header http.Header
		want   string
	}{
		{"absent", http.Header{}, ""},
		{"primary spelling", http.Header{"X-Logos-Workflow-Tag": {"qt-critical"}}, "qt-critical"},
		{"alternate spelling", http.Header{"Logos-Workflow-Tag": {"qt-critical"}}, "qt-critical"},
		{"primary wins", http.Header{"X-Logos-Workflow-Tag": {"a"}, "Logos-Workflow-Tag": {"b"}}, "a"},
		{"unsafe primary falls back", http.Header{"X-Logos-Workflow-Tag": {"a b"}, "Logos-Workflow-Tag": {"b"}}, "b"},
		{"blanks are trimmed", http.Header{"X-Logos-Workflow-Tag": {"  qt-high  "}}, "qt-high"},
		{"a slash is unsafe", http.Header{"X-Logos-Workflow-Tag": {"a/b"}}, ""},
		{"too long", http.Header{"X-Logos-Workflow-Tag": {string(long)}}, ""},
		{"empty", http.Header{"X-Logos-Workflow-Tag": {""}}, ""},
	} {
		if got := workflowTag(tc.header); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSLOTiers(t *testing.T) {
	for slo, want := range map[string]int{"ux-critical": 10, "ux-high-prio": 5, "ux-background": 1, "": 1, "other": 1} {
		if got := sloTier(slo); got != want {
			t.Errorf("%q: got %d, want %d", slo, got, want)
		}
	}
}

func TestCallerRank(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    identity.Caller
		want int
	}{
		{"production type", identity.Caller{EnvironmentType: "production", Role: "app_developer"}, 7},
		{"test type", identity.Caller{EnvironmentType: "test", Role: "logos_admin"}, 6},
		{"free text prod without a type", identity.Caller{Environment: "Prod"}, 7},
		{"free text testing without a type", identity.Caller{Environment: "testing"}, 6},
		{"the type beats the free text", identity.Caller{EnvironmentType: "development", Environment: "production", Role: "app_admin"}, 4},
		{"development ranks by role", identity.Caller{EnvironmentType: "development", Role: "app_developer"}, 3},
		{"logos admin", identity.Caller{Role: "logos_admin"}, 5},
		{"unknown role", identity.Caller{Role: "x"}, 1},
		{"batch line trails everyone", identity.Caller{EnvironmentType: "production", BatchLine: true}, -1},
	} {
		if got := callerRank(tc.c); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestQueuePriorityOrdersTierThenRankThenTeam(t *testing.T) {
	team := func(priority int) identity.Caller {
		return identity.Caller{EnvironmentType: "test", TeamPriority: priority}
	}
	if q := queuePriority(team(0), sloAttribution{tier: tierHigh}); q != (worker.QueuePriority{Value: 5, Role: 6, Team: 5}) {
		t.Fatalf("an unset team priority queues as Normal: %+v", q)
	}
	if q := queuePriority(team(9), sloAttribution{}); q.Value != 1 {
		t.Fatalf("a request without a step runs in the background: %+v", q)
	}
	if q := queuePriority(identity.Caller{BatchLine: true, TeamPriority: 9}, sloAttribution{tier: tierCritical}); q.Value != 1 || q.Role != -1 {
		t.Fatalf("a batch line trails every caller: %+v", q)
	}
	critical := queuePriority(team(1), sloAttribution{tier: tierCritical})
	production := queuePriority(identity.Caller{EnvironmentType: "production", TeamPriority: 1}, sloAttribution{tier: tierHigh})
	development := queuePriority(identity.Caller{EnvironmentType: "development", Role: "app_developer", TeamPriority: 9}, sloAttribution{tier: tierHigh})
	highTeam := queuePriority(team(9), sloAttribution{tier: tierHigh})
	lowTeam := queuePriority(team(1), sloAttribution{tier: tierHigh})
	if !critical.Before(production) {
		t.Error("the tier decides before the caller rank")
	}
	if !production.Before(highTeam) || !highTeam.Before(development) {
		t.Error("inside one tier a production key goes before a test key before a development key, whatever the team")
	}
	if !highTeam.Before(lowTeam) || lowTeam.Before(highTeam) {
		t.Error("inside one tier and rank the team with the higher priority goes first")
	}
}

func TestTeamPrivacyCeiling(t *testing.T) {
	one := 1
	for _, tc := range []struct {
		scope string
		team  *int
		want  string
	}{
		{"LOCAL", &one, "LOCAL"},
		{"EU", &one, "CLOUD_IN_EU_BY_US_PROVIDER"},
		{"WORLDWIDE", &one, "THIRD_PARTY_HARDWARE"},
		{"", &one, "LOCAL"},
		{"MARS", &one, "LOCAL"},
		{"WORLDWIDE", nil, "CLOUD_NOT_IN_EU_BY_US_PROVIDER"},
	} {
		if got := teamPrivacy(identity.Caller{Team: tc.team, PrivacyScope: tc.scope}); got != tc.want {
			t.Errorf("scope %q: got %q, want %q", tc.scope, got, tc.want)
		}
	}
}

func TestVirtualModelCanOnlyTightenTheTeamCeiling(t *testing.T) {
	one := 1
	worldwide := identity.Caller{Team: &one, PrivacyScope: "WORLDWIDE"}
	p := teamPolicy(worldwide)
	if fault := p.applyVirtual("logos-v1__policy_default=false_privacy=LOCAL", true); fault != nil || p.privacy != "LOCAL" {
		t.Fatalf("a stricter request applies: %v %q", fault, p.privacy)
	}
	local := identity.Caller{Team: &one, PrivacyScope: "LOCAL"}
	p = teamPolicy(local)
	if fault := p.applyVirtual("logos-v1__policy_default=false_privacy=THIRD_PARTY_HARDWARE", true); fault != nil || p.privacy != "LOCAL" {
		t.Fatalf("a looser request never widens the team ceiling: %v %q", fault, p.privacy)
	}
}
