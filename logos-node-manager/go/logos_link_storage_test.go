package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A poll can repeat an order before the first status reaches the service.
// A rejection would close the step even if the manager is still deploying it.
func TestLinkRedeliveryWithReadOnlyStore(t *testing.T) {
	var reports []Record
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		for _, item := range b["deployments"].([]any) {
			reports = append(reports, Record(item.(map[string]any)))
		}
		return reportReply(200, `{"acked":["step"]}`)
	})
	saved := saveLinkRecord(t, l, "step", "pulling")
	if err := os.Chmod(l.directory, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(l.directory, 0700)
	attached, err := submitRecord(l.directory, newRecord(l.directory, "step", "v2", "retry"))
	if err != nil || attached["requested_at"] != saved["requested_at"] || attached["phase"] != "pulling" {
		t.Errorf("could not attach to the published order: %v", err)
	}
	l.accept(Record{"orders": []any{map[string]any{"id": "step", "tag": "v2"}}})
	if err := l.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0]["phase"] != "pulling" || reports[0]["requested_at"] != saved["requested_at"] {
		t.Fatalf("duplicate delivery contradicted the saved phase: %v", reports)
	}
}

func TestLinkRedeliveryWithUnreadableRecord(t *testing.T) {
	var reports []any
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		reports = append(reports, b["deployments"].([]any)...)
		return reportReply(200, `{"acked":["step"]}`)
	})
	saved := saveLinkRecord(t, l, "step", "pulling")
	path := filepath.Join(l.directory, "step.json")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	// A symlink loop forces a read error even when the tests run as root.
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}
	reply := Record{"orders": []any{map[string]any{"id": "step", "tag": "v2"}}}
	err := l.accept(reply)
	if _, ok := errors.AsType[*os.PathError](err); !ok || len(l.rejected) != 0 {
		t.Errorf("expected a retryable read failure, got %v and rejections %v", err, l.rejected)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if err := l.accept(reply); err != nil {
		t.Fatal(err)
	}
	if err := l.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("expected one report after recovery, got %v", reports)
	}
	got := reports[0].(map[string]any)
	if got["phase"] != "pulling" || got["requested_at"] != saved["requested_at"] {
		t.Fatal("lost the original order", got)
	}
}

func TestLinkStorageFailureRequiresFreshPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := linkFixture(t, nil)
		// Block publication without depending on the test process's permissions.
		if err := os.WriteFile(l.directory, nil, 0600); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		var times []int
		http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
			checkPoll(t, req, "worker", "")
			times = append(times, int(time.Since(start)/time.Second))
			switch len(times) {
			case 1, 2:
				return reportReply(200, `{"orders":[{"id":"live","tag":"v2"},{"id":"withdrawn","tag":"v2"}]}`)
			case 3:
				if err := os.Rename(l.directory, l.directory+".old"); err != nil {
					t.Fatal(err)
				}
				return reportReply(200, `{"orders":[{"id":"live","tag":"v2"},{"id":"bad","tag":"previous"}]}`)
			default:
				cancel()
				return nil, context.Canceled
			}
		})
		l.intake(ctx)
		if !slices.Equal(times, []int{0, 5, 15, 16}) {
			t.Errorf("poll times: %v", times)
		}
		records := readRecords(t, l.directory)
		if len(records) != 1 || records[0]["id"] != "live" || records[0]["from_logos"] != true {
			t.Fatalf("expected only the redelivered order: %v", records)
		}
		if len(l.rejected) != 1 || l.rejected[0]["id"] != "bad" {
			t.Fatalf("permanent refusals: %v", l.rejected)
		}
	})
}
