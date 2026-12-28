package worker

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// All maintenance state shares Registry.mu with selection and lane bookings.
// A granted lease excludes new work before its first drain result is returned.
type maintenanceLeases struct {
	now                  func() time.Time
	ttl, settle, maximum time.Duration
	hourly               int
	leases               map[int64]*nodeLease
	history              map[int64]map[string]*rememberedDeployment
	reports              map[int64][]time.Time
}
type nodeLease struct {
	deployment           string
	last, deadline, idle time.Time
}
type rememberedDeployment struct {
	start   time.Time
	revoked bool
}

func numberSetting(name string, fallback float64) float64 {
	v, e := strconv.ParseFloat(strings.TrimSpace(os.Getenv(name)), 64)
	if e != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	return v
}
func newMaintenanceLeases() *maintenanceLeases {
	return &maintenanceLeases{now: time.Now, ttl: 30 * time.Minute, settle: time.Duration(numberSetting("LOGOS_NODE_DRAIN_SETTLE_S", 10) * 1e9), maximum: time.Duration(numberSetting("LOGOS_NODE_MAINTENANCE_MAX_LEASE_S", 7200) * 1e9), hourly: int(numberSetting("LOGOS_NODE_MAINTENANCE_REPORTS_PER_HOUR", 20)), leases: map[int64]*nodeLease{}, history: map[int64]map[string]*rememberedDeployment{}, reports: map[int64][]time.Time{}}
}
func (r *Registry) IsCordoned(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cordonedLocked(id)
}
func (r *Registry) cordonedLocked(id int64) bool {
	m := r.maintenance
	if m == nil {
		return false
	}
	l := m.leases[id]
	if l == nil {
		return false
	}
	now := m.now()
	if !now.Before(l.deadline) || now.Sub(l.last) > m.ttl {
		r.releaseLeaseLocked(id)
		return false
	}
	return true
}
func (r *Registry) releaseLeaseLocked(id int64) {
	delete(r.maintenance.leases, id)
	if s := r.sessions[id]; s != nil && s.restorePending {
		s.requestRestore()
	}
	r.wakeScheduler()
}

func (r *Registry) expireLeasesLocked() {
	for id := range r.maintenance.leases {
		r.cordonedLocked(id)
	}
}
func (r *Registry) nameLocked(id int64) string {
	if s := r.sessions[id]; s != nil && s.Worker != "" {
		return s.Worker
	}
	return fmt.Sprintf("provider %d", id)
}
func (r *Registry) soleReplicaLocked(id int64) []string {
	names := map[string]bool{}
	if s := r.sessions[id]; s != nil {
		for _, k := range s.Capabilities {
			names[k] = true
		}
	}
	for k, s := range r.sessions {
		if k == id {
			continue
		}
		if _, e := r.active(k); e != nil || r.cordonedLocked(k) {
			continue
		}
		for _, name := range s.Capabilities {
			delete(names, name)
		}
	}
	out := make([]string, 0, len(names))
	for k := range names {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
func (r *Registry) nodeLocked(id int64) map[string]any {
	s := r.sessions[id]
	if s == nil {
		return map[string]any{"online": false, "session_id": nil, "version_checksum": nil, "first_status_received": false}
	}
	_, e := r.active(id)
	return map[string]any{"online": e == nil, "session_id": s.ID, "version_checksum": s.versionChecksum(), "first_status_received": s.HasStatus}
}
func (r *Registry) drainLocked(id int64, l *nodeLease, out map[string]any) {
	s := r.sessions[id]
	tracked, total := 0, 0
	if s != nil {
		for _, n := range s.warm.active {
			tracked += max(0, n)
		}
		var lanes []laneTelemetry
		_ = json.Unmarshal(s.Runtime["lanes"], &lanes)
		for _, v := range lanes {
			total += int(max(signalNumber(v.Active), signalNumber(v.Backend.Running))) + int(signalNumber(v.Backend.Waiting))
		}
	}
	out["in_flight"] = map[string]int{"orchestrator": tracked, "worker": total}
	out["idle_for_s"] = 0.0
	out["drained"] = s == nil
	if s == nil {
		return
	}
	now := r.maintenance.now()
	if tracked != 0 || total != 0 {
		l.idle = time.Time{}
		return
	}
	if l.idle.IsZero() {
		l.idle = now
	}
	duration := now.Sub(l.idle)
	out["idle_for_s"] = math.RoundToEven(duration.Seconds()*10) / 10
	out["drained"] = duration >= r.maintenance.settle
}
func (r *Registry) holdLocked(id int64, deployment, busy string) map[string]any {
	m := r.maintenance
	r.expireLeasesLocked()
	now := m.now()
	past := m.history[id][deployment]
	denied := func(why string) map[string]any { return map[string]any{"status": "denied", "reason": why} }
	if past != nil {
		if past.revoked {
			return denied("lease_revoked")
		}
		if !now.Before(past.start.Add(m.maximum)) {
			return denied("lease_duration_exceeded")
		}
	}
	lease := m.leases[id]
	if lease == nil {
		if past == nil && len(m.history[id]) >= 4096 {
			return denied("deployment_history_full")
		}
		for other := range m.leases {
			n := denied("another_node_in_maintenance")
			n["holder"] = r.nameLocked(other)
			return n
		}
		if s := r.sessions[id]; s != nil && s.calibrating {
			return denied("calibrating")
		}
		if busy != "" {
			return denied(busy)
		}
		if past == nil {
			past = &rememberedDeployment{start: now}
			if m.history[id] == nil {
				m.history[id] = map[string]*rememberedDeployment{}
			}
			m.history[id][deployment] = past
		}
		lease = &nodeLease{deployment: deployment, deadline: past.start.Add(m.maximum)}
		m.leases[id] = lease
	} else if lease.deployment != deployment {
		return denied("held_by_other_deployment")
	}
	lease.last = now
	answer := r.nodeLocked(id)
	answer["status"] = "granted"
	answer["sole_replica_models"] = r.soleReplicaLocked(id)
	r.drainLocked(id, lease, answer)
	return answer
}

// A renewal never asks the database about work that appeared after the grant.
// Testing the lease and renewing it under one lock also covers expiry at this boundary.
func (r *Registry) renewHeld(id int64, deployment string) (map[string]any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.cordonedLocked(id) {
		return nil, false
	}
	return r.holdLocked(id, deployment, ""), true
}

func (r *Registry) maintenanceOp(id int64, deployment, op, busy string) (int, map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.maintenance == nil {
		r.maintenance = newMaintenanceLeases()
	}
	m := r.maintenance
	if op == "cordon" {
		return 200, r.holdLocked(id, deployment, busy)
	}
	if op != "release" {
		r.expireLeasesLocked()
	}
	lease := m.leases[id]
	switch op {
	case "status":
		ans := r.nodeLocked(id)
		ans["status"] = "no_lease"
		if lease != nil && lease.deployment == deployment {
			lease.last = m.now()
			ans["status"] = "leased"
			r.drainLocked(id, lease, ans)
		}
		return 200, ans
	case "admin-release":
		if lease == nil {
			return 404, map[string]any{"detail": "The node has no maintenance lease"}
		}
		if lease.deployment != deployment {
			return 409, map[string]any{"detail": "The node holds a different deployment lease; refresh the status"}
		}
		m.history[id][deployment].revoked = true
		r.releaseLeaseLocked(id)
		return 200, map[string]any{"released": true, "provider_id": id, "deployment_id": deployment}
	default:
		if lease == nil {
			return 200, map[string]any{"status": "no_lease"}
		}
		if lease.deployment != deployment {
			return 200, map[string]any{"status": "held_by_other_deployment"}
		}
		r.releaseLeaseLocked(id)
		return 200, map[string]any{"status": "released"}
	}
}
func (r *Registry) maintenanceStatus() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []map[string]any{}
	if r.maintenance == nil {
		return out
	}
	m := r.maintenance
	r.expireLeasesLocked()
	now := m.now()
	for id, l := range m.leases {
		out = append(out, map[string]any{"provider_id": id, "provider_name": r.nameLocked(id), "deployment_id": l.deployment, "age_s": now.Sub(m.history[id][l.deployment].start).Seconds(), "remaining_s": max(0.0, min(l.deadline.Sub(now).Seconds(), l.last.Add(m.ttl).Sub(now).Seconds()))})
	}
	return out
}
func (r *Registry) acceptDeploymentReport(id int64, deployment string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.maintenance == nil {
		r.maintenance = newMaintenanceLeases()
	}
	m := r.maintenance
	now := m.now()
	q := m.reports[id]
	i := 0
	for i < len(q) && !q[i].After(now.Add(-time.Hour)) {
		i++
	}
	q = q[i:]
	if len(q) >= m.hourly {
		m.reports[id] = q
		return "", false
	}
	m.reports[id] = append(q, now)
	return r.nameLocked(id), m.history[id][deployment] != nil
}
