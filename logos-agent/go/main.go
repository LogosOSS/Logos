// The native Agent Core serves worker requests for model traffic and session egress.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

type store interface {
	secStore
	activeTriggers(context.Context) (int, error)
	operatorRetry(context.Context, int64, string) (int64, error)
	queueManual(context.Context, manualSession, string) (int64, error)
	moveSession(context.Context, int64, string, string) error
	sessionCounts(context.Context) (map[string]int, error)
	runner(context.Context) (*runnerStatus, error)
	saveControls(context.Context, controlsUpdate, string) error
	loadInstructions(context.Context) (instructionView, error)
	storeInstructions(context.Context, instructionUpdate, string) error
	localModels(context.Context) localPolicy
	cloudChoices(context.Context) ([]cloudChoice, error)
	inferenceSelection(context.Context) (selection, error)
	saveSelection(context.Context, selection, string) error
	workspaces(context.Context) ([]workspace, error)
	createWorkspace(context.Context, string, string, string) (workspace, error)
	deleteWorkspace(context.Context, int64) error
	repositories(context.Context) (json.RawMessage, error)
	summaries(context.Context, *int64, string, *int64, int64) ([]json.RawMessage, error)
	cancelQueued(context.Context, int64) (bool, error)
	workerRead(context.Context, string, string, map[string]any) (json.RawMessage, error)
	write(context.Context, string, workerWrite) (json.RawMessage, int64, error)
	session(context.Context, int64) (sessionRef, error)
	workerReady(context.Context, string) (bool, error)
	events(context.Context, int64, int64, int64) ([]event, error)
	role(context.Context, string) (string, error)
	PingContext(context.Context) error
	registered(context.Context, string, string, string) (bool, error)
	grant(context.Context, string, int64) (egressGrant, error)
	pendingVolumes(context.Context) ([]volumeCleanup, error)
	removeVolume(context.Context, int64) error
	heartbeat(context.Context, identity, heartbeat) (time.Time, error)
}

type agentAPI struct {
	fleetPlans       fleetReadPlan
	securityState    pollState
	triggers         pollState
	github           gitHubClient
	controlsCache    operatorControls
	instructionCache instructionCache
	orchestrator     *http.Client
	auth             operatorAuth
	store            store
	models           map[string]*http.Transport
	commands         workerCommands
	contact          contactLog
	watchers         eventWatchers
}

func setting(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func serve(ctx context.Context, listener net.Listener) error {
	if enabled("LOGOS_AGENT_AUTH_DISABLED") && !enabled("LOGOS_AGENT_DEV_MODE") {
		return errors.New("LOGOS_AGENT_AUTH_DISABLED requires LOGOS_AGENT_DEV_MODE")
	}
	address := net.JoinHostPort(setting("DB_HOST", "logos-db"), setting("DB_PORT", "5432"))
	dsn := url.URL{Scheme: "postgres", Host: address, Path: "/" + setting("DB_NAME", "logosdb"),
		User:     url.UserPassword(setting("DB_USER", "postgres"), os.Getenv("DB_PASSWORD")),
		RawQuery: url.Values{"sslmode": {setting("PGSSLMODE", "prefer")}}.Encode()}
	db, err := sql.Open("postgres", dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	api := newAPI(database{db}, "/run")
	defer api.close()
	if err := api.github.verify(ctx); err != nil {
		return err
	}
	policy := api.store.localModels(ctx)
	if !policy.OK {
		log.Printf("Local sessions cannot start until the model policy is satisfied: %s", policy.Detail)
	}
	stopBackground := api.background(ctx, database{db})
	defer stopBackground()
	server := http.Server{Handler: api, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second}
	serving := make(chan error, 1)
	go func() { serving <- server.Serve(listener) }()
	select {
	case err := <-serving:
		return err
	case <-ctx.Done():
		// Active inference streams drain while Docker enforces the deployment grace period.
		return server.Shutdown(context.WithoutCancel(ctx))
	}
}

func newAPI(s store, sockets string) *agentAPI {
	models := make(map[string]*http.Transport)
	for _, mode := range []string{"local", "cloud"} {
		socket := fmt.Sprintf("%s/logos-agent-%s/gateway.sock", sockets, mode)
		models[mode] = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				d := net.Dialer{Timeout: 5 * time.Second}
				conn, err := d.DialContext(ctx, "unix", socket)
				if err != nil {
					return nil, err
				}
				return gatewayConn{conn}, nil
			},
			DisableCompression: true, ResponseHeaderTimeout: 30 * time.Minute,
			IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 64,
		}
	}
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &agentAPI{github: gitHubClient{client: client}, controlsCache: operatorControls{state: persistedControls{Mode: "paused", Reason: "the runner has not read its controls yet"}}, instructionCache: instructionCache{state: defaultInstructions()}, orchestrator: client, store: s, models: models, commands: workerCommands{pending: make(map[string]*pendingCommand)}}
}

func (a *agentAPI) close() {
	a.fleetPlans.close()
	a.orchestrator.CloseIdleConnections()
	for _, pool := range a.models {
		pool.CloseIdleConnections()
	}
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func reject(w http.ResponseWriter, status int, detail string) {
	respond(w, status, map[string]string{"detail": detail})
}

func (a *agentAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if coreDocumentsOrRedirect(w, r) {
		return
	}
	if r.URL.Path == "/health" && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		reject(w, 405, "Method Not Allowed")
		return
	}
	if r.URL.Path == "/security" || strings.HasPrefix(r.URL.Path, "/security/") {
		a.securityRoutes(w, r)
		return
	}
	if r.URL.Path == "/health" && r.Method == http.MethodGet {
		ok := a.store.PingContext(r.Context()) == nil
		status := "degraded"
		if ok {
			status = "ok"
		}
		respond(w, 200, map[string]any{"database": ok, "status": status})
		return
	}
	if r.URL.Path == "/triggers" {
		a.triggerStatus(w, r)
		return
	}
	if r.URL.Path == "/capacity" {
		a.capacityRoute(w, r)
		return
	}
	if r.URL.Path == "/workspace-storage" {
		a.workspaceStorage(w, r)
		return
	}
	if r.URL.Path == "/controls" {
		a.controls(w, r)
		return
	}
	if r.URL.Path == "/instructions" {
		a.instructions(w, r)
		return
	}
	if r.URL.Path == "/models" || r.URL.Path == "/inference-settings" {
		a.modelSettings(w, r)
		return
	}
	if r.URL.Path == "/workspaces" || strings.HasPrefix(r.URL.Path, "/workspaces/") || r.URL.Path == "/repositories" {
		a.workspaceRoutes(w, r)
		return
	}
	if r.URL.Path == "/sessions" {
		if r.Method == http.MethodPost {
			a.createSession(w, r)
			return
		}
		a.sessionList(w, r, nil)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/sessions/") {
		a.sessions(w, r)
		return
	}
	route, ok := strings.CutPrefix(r.URL.Path, "/worker/v1/")
	if !ok {
		reject(w, 404, "Not Found")
		return
	}
	model, modelRoute := strings.CutPrefix(route, "model/")
	mode, path, hasVersion := strings.Cut(model, "/v1/")
	modelRoute = modelRoute && hasVersion && mode != "" && !strings.Contains(mode, "/")
	volumeKey, volumeRemoved := removedVolumeRoute(route)
	replyID, reply := strings.CutPrefix(route, "replies/")
	reply = reply && replyID != "" && !strings.Contains(replyID, "/")
	op, storeRoute := strings.CutPrefix(route, "store/")
	storeRoute = storeRoute && op != "" && !strings.Contains(op, "/")
	if route != "capacity/snapshot" && route != "model/cancel" && !storeRoute && !modelRoute && route != "volumes/pending" && route != "heartbeat" && !reply && !volumeRemoved {
		reject(w, 404, "Not Found")
		return
	}
	if (!modelRoute && r.Method != http.MethodPost) || (modelRoute && !modelMethods[r.Method]) {
		if !modelRoute {
			w.Header().Set("Allow", "POST")
		} else {
			w.Header().Set("Allow", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		reject(w, 405, "Method Not Allowed")
		return
	}
	worker, err := credential(r)
	if err != nil {
		reject(w, 401, err.Error())
		return
	}
	if route == "heartbeat" {
		a.heartbeat(w, r, worker)
		return
	}
	bound, err := a.store.registered(r.Context(), worker.name, worker.environment, worker.installation)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	if !bound {
		reject(w, 409, "Register this worker installation first")
		return
	}
	switch {
	case route == "capacity/snapshot":
		a.schedulerSnapshot(w, r)
	case route == "model/cancel":
		a.cancelModel(w, r, worker.name)
	case storeRoute:
		switch {
		case op == "egress_grant":
			a.egress(w, r, worker.name)
		case receiptOperations[op]:
			a.workerWrite(w, r, worker.name, op)
		case workerReads[op].query != "" || recoveryReads[op] || op == "next_queued_session":
			a.readRPC(w, r, worker.name, op)
		default:
			reject(w, 404, "Unknown worker operation")
		}
	case modelRoute:
		a.model(w, r, worker.name, mode, path)
	case reply:
		a.commands.reply(w, r, worker.name, replyID)
	case route == "volumes/pending":
		rows, err := a.store.pendingVolumes(r.Context())
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 200, rows)
	case volumeRemoved:
		id, err := sessionID(json.RawMessage(strconv.Quote(volumeKey)))
		if err != nil {
			reject(w, 422, "Invalid volume ID")
			return
		}
		if err := a.store.removeVolume(r.Context(), id); err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 200, map[string]bool{"ok": true})
	}
}

type database struct{ *sql.DB }

func (d database) registered(ctx context.Context, worker, env, installation string) (bool, error) {
	var exists bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM agent_worker_registry WHERE worker_id=$1 AND environment=$2 AND installation_id=$3)`, worker, env, installation).Scan(&exists)
	return exists, err
}

type egressGrant struct {
	Status       string   `json:"status"`
	TokenHash    *string  `json:"token_hash"`
	Hosts        []string `json:"hosts"`
	Unrestricted bool     `json:"unrestricted"`
}

func (d database) grant(ctx context.Context, worker string, id int64) (egressGrant, error) {
	var result egressGrant
	var hosts []byte
	// Worker ownership and the live repository grant are read in one snapshot.
	err := d.QueryRowContext(ctx, `SELECT s.status,s.egress_token_hash,coalesce(tr.agent_egress_hosts,'[]'::jsonb),
		coalesce(tr.agent_egress_unrestricted,false)
		FROM agent_sessions s LEFT JOIN team_repositories tr ON tr.id=s.team_repository_id
		AND tr.agent_enabled AND lower(tr.repo_slug)=lower(s.repo_slug)
		WHERE s.id=$1 AND s.worker_id=$2`, id, worker).Scan(&result.Status, &result.TokenHash, &hosts, &result.Unrestricted)
	if err == nil {
		err = json.Unmarshal(hosts, &result.Hosts)
	}
	return result, err
}

func (a *agentAPI) egress(w http.ResponseWriter, r *http.Request, worker string) {
	var args map[string]json.RawMessage
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&args); err != nil || len(args) != 1 || decoder.Decode(new(json.RawMessage)) != io.EOF {
		reject(w, 422, "Invalid worker operation arguments")
		return
	}
	id, err := sessionID(args["session_id"])
	if err != nil {
		reject(w, 422, "Invalid worker operation arguments")
		return
	}
	grant, err := a.store.grant(r.Context(), worker, id)
	if errors.Is(err, sql.ErrNoRows) {
		reject(w, 404, "Session is not assigned to this worker")
		return
	}
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	respond(w, 200, grant)
}

func main() {
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "--healthcheck" {
			log.Fatal("usage: logos-agent-api [--healthcheck]")
		}
		if err := checkCoreHealth("http://127.0.0.1:8082/health"); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", ":8082")
	if err != nil {
		log.Fatal(err)
	}
	if err := serve(ctx, listener); err != nil {
		log.Fatal(err)
	}
}
