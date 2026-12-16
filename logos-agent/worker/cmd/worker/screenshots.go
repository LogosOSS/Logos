package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var shotSlug = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func screenshotPage(base, path string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid Dev URL")
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "\\\r\n") {
		return "", errors.New("invalid Dev page path")
	}
	full, err := url.Parse(strings.TrimRight(u.String(), "/") + path)
	if err != nil || full.Host != u.Host || full.Scheme != u.Scheme {
		return "", errors.New("invalid Dev capture origin")
	}
	return full.String(), nil
}
func (s *sessionManager) holdCapture(ctx context.Context, mb int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	key, err := uuid()
	if err != nil {
		return "", err
	}
	for {
		s.admission.Lock()
		var occupied int
		err = s.w.core.store(ctx, "reserved_memory_mb", record{"default_mb": s.w.cfg.defaultMB}, false, &occupied)
		if err == nil && mb <= s.w.budgetMB-occupied-s.held() {
			s.mu.Lock()
			s.reserved[key] = mb
			s.mu.Unlock()
			s.admission.Unlock()
			return key, nil
		}
		s.admission.Unlock()
		if err != nil {
			return "", err
		}
		if err = wait(ctx, 10*time.Second); err != nil {
			return "", err
		}
	}
}
func (s *sessionManager) capture(ctx context.Context, row record) error {
	if row["no_push"] == true || stringAt(row, "repo_slug") != "" {
		return nil
	}
	paths := readStrings(row["screenshot_paths"])
	if len(paths) == 0 {
		return nil
	}
	id := idAt(row, "id")
	if row["deploy_to_dev"] == true {
		return s.event(ctx, id, "screenshot", record{"status": "skipped", "reason": "The requested automatic Dev deployment is no longer supported."})
	}
	j := jobFiles{id: id, mb: int(idAt(row, "memory_mb")), artDir: filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id))}
	if j.mb <= 0 {
		j.mb = s.w.cfg.defaultMB
	}
	if _, err := ensureRealDir(j.artDir, "screenshots", envInt("LOGOS_AGENT_SESSION_UID", 10001)); err != nil {
		return err
	}
	vol, err := s.w.engine.volume(ctx, s.w.cfg.artVolume, map[string]string{"logos.agent": "artifacts"})
	if err != nil {
		return err
	}
	if !safeMount(vol.Mountpoint) {
		return errors.New("invalid artifact volume mountpoint")
	}
	j.artBind = filepath.Join(vol.Mountpoint, fmt.Sprint(id))
	for idx, path := range paths[:min(len(paths), 10)] {
		page, err := screenshotPage(env("LOGOS_AGENT_DEV_BASE_URL", "https://logos-dev.aet.cit.tum.de"), path)
		if err != nil {
			continue
		}
		slug := strings.Trim(shotSlug.ReplaceAllString(path, "-"), "-")
		if slug == "" {
			slug = "page"
		}
		name := fmt.Sprintf("%02d-%s.png", idx, boundedText(slug, 160))
		key, err := s.holdCapture(ctx, j.mb)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return s.event(ctx, id, "screenshot", record{"status": "skipped", "reason": "the memory budget had no room for the screenshot container"})
		}
		capture, stop := context.WithTimeout(ctx, 180*time.Second)
		err = s.runHelper(capture, j, map[string]string{"LOGOS_SESSION_PHASE": "screenshot", "page": page, "output": "/artifacts/screenshots/" + name}, s.w.cfg.egressNet, nil)
		stop()
		s.mu.Lock()
		delete(s.reserved, key)
		s.mu.Unlock()
		if err == nil {
			if err = s.event(ctx, id, "screenshot", record{"name": name}); err != nil {
				return err
			}
		}
	}
	return nil
}
