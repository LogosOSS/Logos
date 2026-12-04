package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

type resources struct {
	MaxParallel   *int            `json:"max_parallel"`
	SessionMemory *int            `json:"session_memory_mb"`
	Budget        *int            `json:"budget_mb"`
	Host          *int            `json:"host_mb"`
	CloudRelay    bool            `json:"cloud_relay"`
	Held          int             `json:"held_mb"`
	Memory        map[int64]int64 `json:"memory"`
}

type heartbeat struct {
	Ready     *bool     `json:"ready"`
	Resources resources `json:"resources"`
}

func (h heartbeat) valid() bool {
	r := h.Resources
	return h.Ready != nil && r.MaxParallel != nil && *r.MaxParallel >= 0 && r.SessionMemory != nil && *r.SessionMemory > 0 &&
		r.Budget != nil && *r.Budget >= 0 && (r.Host == nil || *r.Host > 0) && r.Held >= 0 && r.Memory != nil && len(r.Memory) <= 1024
}

var errDifferentWorker = errors.New("A different worker installation is bound to this environment")
var errLocalJobs = errors.New("Drain the local agent sessions before registering the worker")

func (d database) heartbeat(ctx context.Context, w identity, body heartbeat) (time.Time, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	var contact time.Time
	res, err := json.Marshal(body.Resources)
	if err != nil {
		return contact, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_worker_registry(environment,worker_id,installation_id,last_contact,ready,resources)
		VALUES($1,$2,$3,now(),$4,$5::jsonb) ON CONFLICT(singleton) DO UPDATE SET last_contact=now(),
		ready=EXCLUDED.ready,resources=EXCLUDED.resources WHERE agent_worker_registry.environment=EXCLUDED.environment
		AND agent_worker_registry.worker_id=EXCLUDED.worker_id AND agent_worker_registry.installation_id=EXCLUDED.installation_id
		RETURNING last_contact`, w.environment, w.name, w.installation, *body.Ready, string(res)).Scan(&contact)
	if errors.Is(err, sql.ErrNoRows) {
		return contact, errDifferentWorker
	}
	if err != nil {
		return contact, err
	}
	var localRunning bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE worker_id IS NULL
		AND status IN ('starting','running','paused','finalizing'))`).Scan(&localRunning); err != nil {
		return contact, err
	}
	if localRunning {
		return contact, errLocalJobs
	}
	return contact, tx.Commit()
}

type contactLog struct {
	mu     sync.Mutex
	worker string
	ready  bool
	last   time.Time
}

func (c *contactLog) observe(worker string, ready bool, contact time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if worker != c.worker || ready != c.ready || now.Sub(c.last) >= 30*time.Second {
		log.Printf("Worker %q ready=%t, last contact %s", worker, ready, contact.Format(time.RFC3339Nano))
		c.worker, c.ready, c.last = worker, ready, now
	}
}

func (a *agentAPI) heartbeat(w http.ResponseWriter, r *http.Request, worker identity) {
	body := heartbeat{Resources: resources{CloudRelay: true, Memory: make(map[int64]int64)}}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&body); err != nil || !body.valid() || decoder.Decode(new(json.RawMessage)) != io.EOF {
		reject(w, 422, "Invalid worker heartbeat")
		return
	}
	contact, err := a.store.heartbeat(r.Context(), worker, body)
	if errors.Is(err, errDifferentWorker) || errors.Is(err, errLocalJobs) {
		reject(w, 409, err.Error())
		return
	}
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	a.contact.observe(worker.name, *body.Ready, contact)
	commands := []workerCommand{}
	if *body.Ready {
		commands = a.commands.take(worker.name)
	}
	respond(w, 200, map[string]any{"last_contact": contact, "commands": commands})
}

type workerCommand struct {
	ID        string         `json:"id"`
	Operation string         `json:"operation"`
	Arguments map[string]any `json:"arguments"`
}
type workerReply struct {
	status int
	data   []byte
}
type pendingCommand struct {
	command  workerCommand
	owner    string
	sent     bool
	sequence uint64
	result   chan workerReply
}
type workerCommands struct {
	mu       sync.Mutex
	pending  map[string]*pendingCommand
	sequence uint64
}

// An operator request waits in this Core process. Durable execution claims,
// receipts and volume cleanup are independent of these transient replies.
func (q *workerCommands) call(ctx context.Context, owner, op string, args map[string]any) (workerReply, error) {
	var uuid [16]byte
	if _, err := rand.Read(uuid[:]); err != nil {
		return workerReply{}, err
	}
	uuid[6] = uuid[6]&0x0f | 0x40
	uuid[8] = uuid[8]&0x3f | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:])
	p := &pendingCommand{command: workerCommand{id, op, args}, owner: owner, result: make(chan workerReply, 1)}
	q.mu.Lock()
	if len(q.pending) >= 64 {
		q.mu.Unlock()
		return workerReply{}, errors.New("The agent worker has too many pending operator requests")
	}
	q.sequence++
	p.sequence = q.sequence
	q.pending[id] = p
	q.mu.Unlock()
	defer func() { q.mu.Lock(); delete(q.pending, id); q.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	select {
	case result := <-p.result:
		return result, nil
	case <-ctx.Done():
		return workerReply{}, errors.New("The agent worker did not answer in time")
	}
}

func (q *workerCommands) take(owner string) []workerCommand {
	q.mu.Lock()
	defer q.mu.Unlock()
	var waiting []*pendingCommand
	for _, p := range q.pending {
		if p.owner == owner && !p.sent {
			p.sent = true
			waiting = append(waiting, p)
		}
	}
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].sequence < waiting[j].sequence })
	commands := make([]workerCommand, 0, len(waiting))
	for _, p := range waiting {
		commands = append(commands, p.command)
	}
	return commands
}

func commandLimit(op string) int64 {
	switch op {
	case "screenshot":
		if value, err := strconv.ParseInt(os.Getenv("LOGOS_AGENT_SCREENSHOT_MAX_BYTES"), 10, 64); err == nil && value >= 0 {
			return value
		}
		return 25 << 20
	case "messages":
		return 512 << 10
	case "assessment":
		return 1 << 20
	case "storage":
		return 2 << 20
	default:
		return 1024
	}
}

func (q *workerCommands) reply(w http.ResponseWriter, r *http.Request, worker, id string) {
	id, ok := canonicalUUID(id)
	if !ok {
		reject(w, 422, "Invalid operator request ID")
		return
	}
	code, err := strconv.Atoi(r.URL.Query().Get("code"))
	if err != nil {
		reject(w, 422, "Invalid worker reply code")
		return
	}
	q.mu.Lock()
	p := q.pending[id]
	if p == nil || p.owner != worker || !p.sent {
		q.mu.Unlock()
		reject(w, 404, "Operator request has ended")
		return
	}
	q.mu.Unlock()
	limit := commandLimit(p.command.Operation)
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var over *http.MaxBytesError
		if errors.As(err, &over) {
			reject(w, 413, "Worker reply exceeded its size limit")
		} else {
			reject(w, 400, "Incomplete worker reply")
		}
		return
	}
	status := 200
	if code != 200 {
		status = 503
		if code == 404 {
			status = 404
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending[id] != p {
		reject(w, 404, "Operator request has ended")
		return
	}
	delete(q.pending, id)
	p.result <- workerReply{status, data}
	respond(w, 200, map[string]bool{"ok": true})
}
