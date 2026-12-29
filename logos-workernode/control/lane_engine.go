package main

import (
	"maps"
	"os/exec"
	"slices"
	"sync"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

// New lanes inherit per-model defaults. A deliberate reconfiguration takes
// ownership until removal or a successful reload from the node configuration.
type laneStart struct {
	lane.Config
	inherited *lane.Options
	restore   bool // Rollback starts the exact saved configuration.
}

func inheritedLane(c lane.Config) laneStart {
	return laneStart{Config: c, inherited: &c.Engine}
}

func (l *managedLane) restartConfig() laneStart {
	return laneStart{Config: l.config, inherited: l.inherited}
}

type managedLane struct {
	inherited        *lane.Options
	calibrationID    int
	profileState     string
	logs             *recentOutput
	pids             map[int]bool
	stuckVRAM        bool
	launchControls   map[string]string
	engineSignature  string
	blockedFields    []string
	ramHome          string
	recoveryAttempts int
	retryAfter       time.Time
	fatal            bool
	stuckSince       time.Time
	livenessFailures int

	config                   lane.Config
	observation              laneObservation
	sleepGeneration          uint64
	port                     int
	static                   bool
	state                    string
	transition               string
	sleeping                 string
	active                   int
	launch                   time.Time
	coldSeconds, wakeSeconds *float64
	process                  *exec.Cmd
	done                     chan struct{}
	exitCode                 *int
}

type laneEngine struct {
	compileLocks                           sync.Map // cache directory -> *sync.RWMutex
	cacheRecoveries                        map[string]time.Time
	observing                              *laneRefresh
	served                                 map[string]int
	rejected                               map[sharedCalibration]bool
	rebootRequested                        bool
	cacheVersions                          map[string]string
	ram                                    *workerRAMCache
	modelWake                              chan struct{}
	modelQueue                             []string
	fetchingModel                          string
	health                                 device.LiveHealth
	hostMemory                             func() map[string]any
	hfMetadata                             metadataCache
	calSession                             *activeCalibration
	reserved                               []int
	nightly                                map[string][]int
	checksum                               string
	central                                centralState
	mu                                     sync.Mutex
	cfg                                    settings.Config
	profiles                               map[string]map[string]any
	configRevision, settingsRevision       int
	pendingNodeConfig, pendingNodeSettings map[string]any
	settingsBaseline                       map[string]any
	calibratingModel                       string
	calibrating                            bool
	gpu                                    *device.Sampler
	started                                time.Time
	version                                string
	lanes                                  map[string]*managedLane
	order                                  []string
	events                                 []map[string]any
	revision, countRevision                uint64
	changed                                chan struct{}
}

func newLaneEngine(c settings.Config) *laneEngine {
	gpu := device.NewNvidia()
	return &laneEngine{served: map[string]int{}, rejected: map[sharedCalibration]bool{}, health: gpu.LiveHealth(), hostMemory: device.HostMemory, modelWake: make(chan struct{}, 1), cfg: c, profiles: map[string]map[string]any{}, settingsBaseline: map[string]any{}, gpu: gpu, started: time.Now().UTC(), lanes: map[string]*managedLane{}, changed: make(chan struct{}), events: []map[string]any{}}
}
func (e *laneEngine) broadcastLocked() {
	if e.changed != nil {
		close(e.changed)
	}
	e.changed = make(chan struct{})
}
func (e *laneEngine) changedLocked() { e.revision++; e.broadcastLocked() }
func (e *laneEngine) BridgeStatus() (revision, countRevision uint64, counts map[string]int, changes <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	counts = make(map[string]int, len(e.lanes))
	for k, l := range e.lanes {
		counts[k] = l.active
	}
	return e.revision, e.countRevision, counts, e.changed
}
func (e *laneEngine) BridgeEvents() []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	result := slices.Clone(e.events)
	for i, r := range result {
		result[i] = maps.Clone(r)
	}
	return result
}
