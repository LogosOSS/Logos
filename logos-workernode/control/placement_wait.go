package main

import (
	"context"
	"errors"

	"logos.local/worker/device"
	"logos.local/worker/lane"
)

var errGPUTransition = errors.New("GPU held by a pending lane operation")

func (l *managedLane) changingGPUUse() bool {
	return l.state == "starting" || l.transition == "waking" || l.transition == "stopping" || l.transition == "falling_asleep"
}

// Capture the notification under the placement lock. Inference count updates
// share this channel, but only lifecycle changes call for a placement retry.
func (e *laneEngine) waitForChangeLocked(ctx context.Context) error {
	revision := e.revision
	for revision == e.revision {
		changed := e.changed
		e.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		e.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (e *laneEngine) claim(ctx context.Context, request laneStart, static bool, budget *budgetObservation, replacing *managedLane) (*managedLane, lane.Launch, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		if err := e.waitForSleepLocked(ctx); err != nil {
			return nil, lane.Launch{}, err
		}
		l, launch, err := e.claimLocked(request, static, budget, replacing)
		if !errors.Is(err, errGPUTransition) {
			return l, launch, err
		}
		if err := e.waitForChangeLocked(ctx); err != nil {
			return nil, lane.Launch{}, err
		}
	}
}

// Try disjoint GPUs first. Wait only when removing temporary occupancy
// would make the placement feasible. Fixed reservations never cause a wait.
func (e *laneEngine) placeLocked(c lane.Config, snap device.Summary, replacing *managedLane, blocked []int, nightly bool) (lane.Config, error) {
	var all []int
	for _, d := range snap.Devices {
		all = append(all, d.Extra.Index)
	}
	var residents []lane.Resident
	busy := false
	for _, other := range e.lanes {
		if other == replacing {
			continue
		}
		devices := lane.Indices(launchGPUs(other.config), all)
		transient := other.changingGPUUse()
		if transient && len(devices) == 0 && !nightly {
			return lane.Config{}, errGPUTransition
		}
		busy = busy || transient
		share := lane.Estimate(other.config, e.profiles[other.config.Model]) / float64(max(1, len(devices)))
		residents = append(residents, lane.Resident{Devices: devices, Share: share, Awake: other.state == "loaded" && other.sleeping != "sleeping", Starting: transient})
	}
	place := func() (lane.Config, error) {
		return lane.PlaceWithBudget(c, e.cfg, snap, e.profiles[c.Model], residents, blocked, nightly)
	}
	placed, err := place()
	if err == nil || !busy || nightly {
		return placed, err
	}
	for i := range residents {
		residents[i].Starting = false
	}
	if _, retryErr := place(); retryErr == nil {
		return lane.Config{}, errGPUTransition
	}
	return lane.Config{}, err
}

func (e *laneEngine) peerChangingGPUsLocked(l *managedLane) bool {
	selector := launchGPUs(l.config)
	for _, other := range e.lanes {
		if l == other || !other.changingGPUUse() {
			continue
		}
		devices := launchGPUs(other.config)
		if devices == "" || devices == "all" || shareGPU(selector, lane.Indices(devices, nil)) {
			return true
		}
	}
	return false
}
