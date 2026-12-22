package main

import (
	"cmp"
	"context"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type pendingOutcome struct {
	id       string
	sequence uint64
	failures int
	due      time.Time
}

// A CLI deployment's terminal record is durable. One startup scan recovers
// unsent outcomes. After startup, finish() queues each terminal record.
var cliOutcomes = struct {
	sync.Mutex
	directory string
	scanned   bool
	entries   map[string]pendingOutcome
	sequence  uint64
}{}

func useReportDirectory(directory string) {
	if cliOutcomes.directory != directory {
		cliOutcomes.directory = directory
		cliOutcomes.scanned = false
		cliOutcomes.sequence = 0
		cliOutcomes.entries = make(map[string]pendingOutcome)
	}
}

func dueOutcome(r Record) bool {
	if r == nil || r["phase"] != "done" || r["outcome"] == nil {
		return false
	}
	if r["reported_at"] != nil || r["from_logos"] == true {
		return false
	}
	return elapsed(r.stringValue("finished_at")) <= time.Hour
}

// The startup scan and finish() both append to the same queue under its lock.
// Retrying a report keeps its original position.
func rememberOutcome(id string) {
	if _, exists := cliOutcomes.entries[id]; exists {
		return
	}
	cliOutcomes.sequence++
	cliOutcomes.entries[id] = pendingOutcome{id: id, sequence: cliOutcomes.sequence}
}

func queueFinishedReport(c change) {
	if filepath.Base(c.directory) != "deployments" || !dueOutcome(c.Record) || !maintenanceEnabled() {
		return
	}
	cliOutcomes.Lock()
	defer cliOutcomes.Unlock()
	useReportDirectory(c.directory)
	rememberOutcome(c.stringValue("id"))
}

func pendingOutcomes(directory string) []pendingOutcome {
	cliOutcomes.Lock()
	defer cliOutcomes.Unlock()
	useReportDirectory(directory)
	if !cliOutcomes.scanned {
		all, err := listRecords(directory)
		if err != nil {
			log.Print(err)
			return nil
		}
		for _, r := range all {
			if dueOutcome(r) {
				rememberOutcome(r.stringValue("id"))
			}
		}
		cliOutcomes.scanned = true
	}
	if len(cliOutcomes.entries) == 0 {
		return nil
	}
	// An earlier delivery can take long enough for later retries to become due.
	// Preserve queue order and check each deadline immediately before delivery.
	return slices.SortedFunc(maps.Values(cliOutcomes.entries), func(a, b pendingOutcome) int {
		return cmp.Compare(a.sequence, b.sequence)
	})
}

func reportFinished(ctx context.Context) {
	if ctx.Err() != nil || !maintenanceEnabled() {
		return
	}
	directory := filepath.Join(stateDirectory(), "deployments")
	for _, pending := range pendingOutcomes(directory) {
		if ctx.Err() != nil {
			return
		}
		if !time.Now().Before(pending.due) {
			pending.deliver(ctx, directory)
		}
	}
}

func (p pendingOutcome) deliver(ctx context.Context, directory string) {
	r, err := loadRecord(directory, p.id)
	if err != nil {
		log.Print(err)
		return
	}
	if dueOutcome(r) {
		body := reportFields(r)
		body["tag"] = r["tag"]
		_, err = maintenanceOnce(ctx, "report", change{directory, r}, body)
		switch {
		case err == nil:
			// A reply received during shutdown still counts. Save it before the next start.
			if err = markReported(directory, p.id); err != nil {
				log.Print(err)
				return
			}
		case ctx.Err() != nil:
			return
		case maintenanceRetryable(err):
			p.scheduleRetry(err)
			return
		default:
			log.Printf("Deployment %s was not reported (%v)", p.id, err)
		}
	}
	cliOutcomes.Lock()
	delete(cliOutcomes.entries, p.id)
	cliOutcomes.Unlock()
}

func (p pendingOutcome) scheduleRetry(err error) {
	p.failures++
	pause := retryAfter(p.failures, 15*time.Second)
	p.due = time.Now().Add(pause)
	cliOutcomes.Lock()
	cliOutcomes.entries[p.id] = p
	cliOutcomes.Unlock()
	log.Printf("Deployment %s was not reported (%v). Retrying in %s", p.id, err, pause)
}
