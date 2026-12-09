package main

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestWorkerDocumentationServesPinnedAssets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(statusHTTP))
	defer server.Close()
	resources := regexp.MustCompile(`<[^>]+(?:src="https://|rel="stylesheet")[^>]*>`)
	integrity := regexp.MustCompile(`integrity="sha384-([A-Za-z0-9+/=]+)"`)
	version := regexp.MustCompile(`@[0-9]+\.[0-9]+\.[0-9]+/`)
	for path, count := range map[string]int{"/docs": 2, "/redoc": 1, "/docs/oauth2-redirect": 0} {
		resp, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		page := string(raw)
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(page, `<html lang="en`) || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
			t.Fatal(path, resp.Status, err)
		}
		tags := resources.FindAllString(page, -1)
		if len(tags) != count {
			t.Fatal(path, tags)
		}
		for _, tag := range tags {
			m := integrity.FindStringSubmatch(tag)
			if !version.MatchString(tag) || len(m) != 2 || !strings.Contains(tag, `crossorigin="anonymous"`) {
				t.Fatal(tag)
			}
			digest, err := base64.StdEncoding.DecodeString(m[1])
			if err != nil || len(digest) != 48 {
				t.Fatal(tag)
			}
		}
	}
}

func TestVLLMHelpersUseInstalledInterpreter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "python3"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := vllmPython(t.Context(), "-m", "logos_worker_node.vllm_probe")
	if cmd.Path != "/opt/venv/bin/python" && cmd.Path != "/usr/local/bin/python3" {
		t.Fatal(cmd.Path)
	}
}
