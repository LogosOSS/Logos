package main

import (
	"context"
	"net/http"
	"testing"
)

func TestLinkLateAckAfterIdentifierReuse(t *testing.T) {
	var l *logosLink
	l = linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		if len(b["deployments"].([]any)) != 1 {
			t.Fatal("expected one UI record")
		}
		// Rotate out the reported entry while the response is outstanding.
		all, err := listRecords(l.directory)
		if err != nil {
			t.Fatal(err)
		}
		pruneRecords(l.directory, all, 0, nil)
		replacement := newRecord(l.directory, "step", "v2", "test")
		replacement["phase"], replacement["outcome"], replacement["finished_at"] = "done", "succeeded", utcNow()
		if _, err := submitRecord(l.directory, replacement); err != nil {
			t.Fatal(err)
		}
		return reportReply(200, `{"acked":["step"]}`)
	})
	saveLinkRecord(t, l, "step", "done")
	if err := l.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored := linkRecord(t, l, "step")
	if stored["from_logos"] != false || stored["reported_at"] != nil {
		t.Error("late UI reply acknowledged the new CLI deployment")
	}
}

// The same source may reuse an ID and tag after the earlier record expires.
func TestOutcomeReceiptMatchesOriginalDeployment(t *testing.T) {
	for _, field := range []string{"tag", "requested_at", "finished_at"} {
		t.Run(field, func(t *testing.T) {
			dir := t.TempDir()
			sent := newRecord(dir, "step", "v1", "test")
			sent["phase"], sent["outcome"], sent["finished_at"] = "done", "succeeded", utcNow()
			if err := saveRecord(dir, sent); err != nil {
				t.Fatal(err)
			}
			replacement, err := loadRecord(dir, "step")
			if err != nil {
				t.Fatal(err)
			}
			if field == "tag" {
				replacement[field] = "v2"
			} else {
				replacement[field] = "2024-01-01T00:00:00Z"
			}
			if err := saveRecord(dir, replacement); err != nil {
				t.Fatal(err)
			}
			if err := markReported(dir, sent); err != nil {
				t.Fatal(err)
			}
			got, err := loadRecord(dir, "step")
			if err != nil || got["reported_at"] != nil || got[field] != replacement[field] {
				t.Fatalf("stale receipt changed %s or its delivery state", field)
			}
		})
	}
}
