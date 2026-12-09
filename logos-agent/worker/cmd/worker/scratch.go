package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const scratchRoot = "/var/lib/logos-agent/verification-scratch"
const scratchLabel = "logos.agent.verifier-scratch"
const markerFile = ".logos-verifier-scratch"
const gib = 1 << 30
const minimumInodes = 16384

var (
	slotName      = regexp.MustCompile(`^verifier-[0-9a-f]{32}$`)
	volumeName    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,127}$`)
	containerName = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	limitNumber   = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)
)

type scratchSpace struct {
	volume, host, slot, marker string
	floor                      uint64
}

func scratchLimit(v string) (uint64, error) {
	if !limitNumber.MatchString(v) {
		return 0, errors.New("verification scratch limit must be a positive integer in GiB, maximum 9999")
	}
	n, err := strconv.ParseUint(v, 10, 64)
	return n * gib, err
}

func verifyMountInfo(data, root, dev string) error {
	found := 0
	for _, line := range strings.Split(data, "\n") {
		before, after, ok := strings.Cut(line, " - ")
		mount, fs := strings.Fields(before), strings.Fields(after)
		if !ok || len(mount) < 6 {
			continue
		}
		if strings.HasPrefix(mount[4], root+"/") {
			return errors.New("verification scratch has nested mounts")
		}
		if mount[4] != root {
			continue
		}
		found++
		flags := strings.Split(mount[5], ",")
		if mount[2] != dev || len(fs) < 3 || (fs[0] != "ext4" && fs[0] != "xfs") || !slices.Contains(flags, "rw") || slices.Contains(flags, "noexec") || !slices.Contains(strings.Split(fs[2], ","), "rw") {
			return errors.New("verification requires a writable, executable ext4 or XFS mount")
		}
	}
	if found != 1 {
		return errors.New("verification scratch needs exactly one mounted volume")
	}
	return nil
}

func (e *engine) scratchHost(ctx context.Context, name string) (string, error) {
	host, err := os.Hostname()
	if err != nil || !containerName.MatchString(host) || !volumeName.MatchString(name) {
		return "", errors.New("verification scratch requires a local Docker volume and the runner's default hostname")
	}
	var v struct {
		Name, Driver, Mountpoint string
		Options                  map[string]string
	}
	if err = e.request(ctx, "GET", "/volumes/"+url.PathEscape(name), nil, &v); err != nil {
		return "", err
	}
	if v.Name != name || v.Driver != "local" || len(v.Options) != 0 || !safeMount(v.Mountpoint) {
		return "", errors.New("verification scratch must be a plain local Docker volume")
	}
	var runner struct {
		ID     string
		Mounts []struct {
			Type, Name, Source, Destination string
			RW                              bool
		}
	}
	if err = e.request(ctx, "GET", "/containers/"+host+"/json", nil, &runner); err != nil {
		return "", err
	}
	matches := 0
	for _, m := range runner.Mounts {
		if m.Destination == scratchRoot {
			if m.Type != "volume" || m.Name != name || m.Source != v.Mountpoint || !m.RW {
				return "", errors.New("runner scratch mount differs from the named Docker volume")
			}
			matches++
		}
	}
	if !strings.HasPrefix(runner.ID, host) || matches != 1 {
		return "", errors.New("cannot establish the Docker mapping of the verification scratch volume")
	}
	return v.Mountpoint, nil
}

func validateScratchRoot(root string) error {
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() || st.Uid != 0 || fi.Mode().Perm()&0022 != 0 {
		return errors.New("verification scratch must be a root-owned directory")
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != root {
		return errors.New("verification scratch cannot use a symlink")
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	// Linux new_encode_dev (the mountinfo column is in major:minor form).
	dev := uint64(st.Dev)
	major := (dev>>8)&0xfff | (dev>>32)&0xfffff000
	minor := dev&0xff | (dev>>12)&0xffffff00
	return verifyMountInfo(string(data), root, fmt.Sprintf("%d:%d", major, minor))
}

func lockScratch(ctx context.Context, root string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || !fi.Mode().IsRegular() || st.Nlink != 1 || st.Uid != 0 || fi.Mode().Perm()&0077 != 0 {
			err = errors.New("verification scratch lock must be a private root-owned regular file")
		}
	}
	for err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			break
		}
		err = wait(ctx, time.Second)
	}
	_ = f.Close()
	return nil, err
}

func (e *engine) wipeSlots(ctx context.Context, root, host string, slots []string) error {
	if len(slots) == 0 {
		return nil
	}
	sources := map[string]bool{}
	for _, slot := range slots {
		if !slotName.MatchString(slot) {
			return errors.New("invalid scratch slot name")
		}
		sources[filepath.Join(host, slot)] = true
	}
	rows, err := e.containers(ctx, true)
	if err != nil {
		return err
	}
	for _, c := range rows {
		if c.Labels[scratchLabel] == "true" {
			return errors.New("verification scratch is still assigned to a Docker container")
		}
		for _, m := range c.Mounts {
			if sources[m.Source] {
				return errors.New("verification scratch is still mounted")
			}
		}
	}
	for _, slot := range slots {
		// Slots are immediate children of the root-only mount. RemoveAll
		// removes symbolic links inside the child without following them.
		if err := os.RemoveAll(filepath.Join(root, slot)); err != nil {
			return err
		}
	}
	return nil
}

func freeScratch() (uint64, uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(scratchRoot, &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), uint64(st.Ffree), nil
}

func (s scratchSpace) pressure() error {
	free, inodes, err := freeScratch()
	if err != nil {
		return err
	}
	if free <= s.floor || inodes <= minimumInodes {
		return errors.New("verification scratch disk pressure limit reached")
	}
	return nil
}

func (e *engine) withScratch(ctx context.Context, run func(context.Context, *scratchSpace) error) error {
	budget, err := scratchLimit(env("LOGOS_AGENT_VERIFICATION_SCRATCH_MAX_GIB", "20"))
	if err != nil {
		return err
	}
	floor, err := scratchLimit(env("LOGOS_AGENT_VERIFICATION_SCRATCH_MIN_FREE_GIB", "10"))
	if err != nil {
		return err
	}
	name := os.Getenv("LOGOS_AGENT_VERIFICATION_SCRATCH_VOLUME")
	host, err := e.scratchHost(ctx, name)
	if err != nil {
		return err
	}
	if err = validateScratchRoot(scratchRoot); err != nil {
		return err
	}
	lock, err := lockScratch(ctx, scratchRoot)
	if err != nil {
		return err
	}
	defer lock.Close()
	entries, err := os.ReadDir(scratchRoot)
	if err != nil {
		return err
	}
	var old []string
	for _, entry := range entries {
		if entry.Name() == ".lock" || entry.Name() == "lost+found" {
			continue
		}
		if !entry.IsDir() || !slotName.MatchString(entry.Name()) {
			return errors.New("unexpected entry at scratch volume root")
		}
		old = append(old, entry.Name())
	}
	if err = e.wipeSlots(ctx, scratchRoot, host, old); err != nil {
		return err
	}
	free, inodes, err := freeScratch()
	if err != nil {
		return err
	}
	if free <= floor+gib || inodes <= minimumInodes {
		return errors.New("insufficient free disk or inodes for verification")
	}
	if free > budget {
		floor = max(floor, free-budget)
	}
	var nonce [48]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	slot := scratchSpace{volume: name, host: host, slot: "verifier-" + hex.EncodeToString(nonce[:16]), marker: hex.EncodeToString(nonce[16:]), floor: floor}
	dir := filepath.Join(scratchRoot, slot.slot)
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	defer func() {
		clean, finish := context.WithTimeout(context.Background(), 15*time.Second)
		defer finish()
		if err := e.wipeSlots(clean, scratchRoot, host, []string{slot.slot}); err != nil {
			log.Printf("retained verification scratch: %v", err)
		}
	}()
	if err = os.WriteFile(filepath.Join(dir, markerFile), []byte(slot.marker), 0444); err != nil {
		return err
	}
	if err = os.Chown(dir, envInt("LOGOS_AGENT_SESSION_UID", 10001), -1); err != nil {
		return err
	}
	if err = slot.pressure(); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- run(runCtx, &slot) }()
	timer := time.NewTicker(250 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case result := <-finished:
			if err = slot.pressure(); err != nil {
				return err
			}
			return result
		case <-ctx.Done():
			cancel()
			<-finished
			return ctx.Err()
		case <-timer.C:
			if err = slot.pressure(); err != nil {
				cancel()
				<-finished
				return err
			}
		}
	}
}
