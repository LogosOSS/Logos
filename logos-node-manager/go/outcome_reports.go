package main

import (
	"context"
	"log"
	"path/filepath"
	"sync"
	"time"
)

type pendingOutcome struct {
	failures int
	due      time.Time
}

// A CLI deployment's terminal record is durable. One startup scan recovers
// unsent outcomes; subsequently finish() queues the individual record.
var cliOutcomes = struct {
	sync.Mutex
	directory string
	scanned   bool
	entries   map[string]pendingOutcome
}{}

func useReportDirectory(directory string) {
	if cliOutcomes.directory != directory {
		cliOutcomes.directory = directory
		cliOutcomes.scanned = false
		cliOutcomes.entries = make(map[string]pendingOutcome)
	}
}

func dueOutcome(r Record) bool {
	return r != nil && r["phase"] == "done" && r["outcome"] != nil && r["reported_at"] == nil && r["from_logos"] != true && elapsed(r.stringValue("finished_at")) <= time.Hour
}

func queueFinishedReport(c change) {
	if filepath.Base(c.directory) != "deployments" || !dueOutcome(c.Record) {
		return
	}
	cliOutcomes.Lock()
	defer cliOutcomes.Unlock()
	useReportDirectory(c.directory)
	id := c.stringValue("id")
	if _, ok := cliOutcomes.entries[id]; !ok {
		cliOutcomes.entries[id] = pendingOutcome{}
	}
}

func reportFinished(ctx context.Context) {
	if !maintenanceEnabled() {
		return
	}
	directory := filepath.Join(stateDirectory(), "deployments")
	cliOutcomes.Lock()
	useReportDirectory(directory)
	if !cliOutcomes.scanned {
		all, err := listRecords(directory)
		if err != nil {
			cliOutcomes.Unlock()
			log.Print(err)
			return
		}
		for _, r := range all {
			if dueOutcome(r) {
				cliOutcomes.entries[r.stringValue("id")] = pendingOutcome{}
			}
		}
		cliOutcomes.scanned = true
	}
	now := time.Now()
	due := map[string]pendingOutcome{}
	for id, pending := range cliOutcomes.entries {
		if !now.Before(pending.due) {
			due[id] = pending
		}
	}
	cliOutcomes.Unlock()
	for id, pending := range due {
		if ctx.Err() != nil {
			return
		}
		r, err := loadRecord(directory, id)
		if err != nil {
			log.Print(err)
			continue
		}
		if dueOutcome(r) {
			body := reportFields(r)
			body["tag"] = r["tag"]
			_, err = maintenanceOnce(ctx, "report", change{directory, r}, body)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				if err = markReported(directory, id); err != nil {
					log.Print(err)
					continue
				}
			} else if maintenanceRetryable(err) {
				pending.failures++
				pending.due = time.Now().Add(retryAfter(pending.failures, 15*time.Second))
				cliOutcomes.Lock()
				cliOutcomes.entries[id] = pending
				cliOutcomes.Unlock()
				log.Printf("Deployment %s: %v", id, err)
				continue
			} else {
				log.Printf("Deployment %s: %v", id, err)
			}
		}
		cliOutcomes.Lock()
		delete(cliOutcomes.entries, id)
		cliOutcomes.Unlock()
	}
}
