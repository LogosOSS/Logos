package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPrefetchInterruptedAfterPublishingTag(t *testing.T) {
	for _, failure := range []string{"exit", "timeout", "inspect"} {
		for _, tag := range []string{"latest", "v2"} {
			t.Run(failure+"/"+tag, func(t *testing.T) {
				f := newWorkerFixture(t)
				previous := f.read(t, "tags/"+tag)
				t.Setenv("NODE_MANAGER_PULL_TIMEOUT_S", "0.2")
				command := dockerCommand
				inspected := false
				dockerCommand = func(args ...string) *exec.Cmd {
					if args[0] == "compose" && strings.Contains(strings.Join(args, " "), " pull ") && failure != "inspect" {
						end := "echo 'pull failed' >&2; exit 1"
						if failure == "timeout" {
							end = "exec sleep 8"
						}
						return exec.Command("/bin/sh", "-c", `echo new > "$NODE_MANAGER_PROJECT_DIR/tags/$IMAGE_TAG"; `+end)
					}
					if failure == "inspect" && !inspected && args[0] == "image" && args[len(args)-1] == "repo:"+tag && f.read(t, "tags/"+tag) == "new" {
						inspected = true
						return exec.Command("/bin/sh", "-c", "echo 'inspect failed' >&2; exit 2")
					}
					return command(args...)
				}
				link := &logosLink{kind: "worker", wake: make(chan struct{}, 1), next: &announcement{"plan", tag}}
				if !link.prefetch(t.Context(), f.engine) || link.download == nil || link.download.State != "failed" {
					t.Fatal(link.download)
				}
				if failure == "timeout" && !strings.Contains(link.download.Message, "timed out") {
					t.Fatal(link.download)
				}
				f.check(t, "running", "old")
				f.check(t, "tags/"+tag, previous)
				f.check(t, "tags/prefetched", "")
				dockerCommand = command
				if failure == "timeout" && tag == "latest" {
					f.run(t, workerOrder("next", "v3"), "succeeded")
				}
			})
		}
	}
}

func TestFailedPrefetchWithoutTagChangeAvoidsCleanup(t *testing.T) {
	f := newWorkerFixture(t)
	t.Setenv("PULL_ERROR", "manifest unavailable")
	for _, tag := range []string{"latest", "v2"} {
		if err := f.engine.prefetch(t.Context(), tag); err == nil {
			t.Fatal("missing pull error")
		}
	}
	trace := f.read(t, "trace")
	if strings.Contains(trace, "rmi ") || strings.Contains(trace, "tag ") {
		t.Fatal(trace)
	}
}

func TestUnknownPrefetchTagIsNeverRemoved(t *testing.T) {
	for _, failPull := range []bool{false, true} {
		f := newWorkerFixture(t)
		command := dockerCommand
		dockerCommand = func(args ...string) *exec.Cmd {
			if args[0] == "compose" && strings.Contains(strings.Join(args, " "), " pull ") {
				end := "exit 0"
				if failPull {
					end = "echo 'pull failed " + strings.Repeat("x", 450) + "' >&2; exit 1"
				}
				return exec.Command("/bin/sh", "-c", `echo foreign > "$NODE_MANAGER_PROJECT_DIR/tags/$IMAGE_TAG"; `+end)
			}
			if args[0] == "image" && f.read(t, "tags/v2") == "foreign" {
				return exec.Command("/bin/sh", "-c", "echo 'inspect failed' >&2; exit 2")
			}
			return command(args...)
		}
		link := &logosLink{kind: "worker", wake: make(chan struct{}, 1), next: &announcement{"plan", "v2"}}
		if !link.prefetch(t.Context(), f.engine) || link.download == nil || link.download.State != "failed" {
			t.Fatal(link.download)
		}
		message := link.download.Message
		if !strings.Contains(message, "could not be verified") || !strings.Contains(message, "inspect failed") || failPull && !strings.Contains(message, "pull failed") {
			t.Fatal(message)
		}
		f.check(t, "tags/v2", "foreign")
		f.check(t, "tags/latest", "old")
	}
}

func TestPrefetchRequiresAnUnambiguousPriorTag(t *testing.T) {
	for name, result := range map[string]string{"empty": "exit 0", "multiple": "printf 'old\\nother\\n'"} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerFixture(t)
			command := dockerCommand
			first := true
			dockerCommand = func(args ...string) *exec.Cmd {
				if first && args[0] == "image" {
					first = false
					return exec.Command("/bin/sh", "-c", result)
				}
				return command(args...)
			}
			if err := f.engine.prefetch(t.Context(), "latest"); err == nil {
				t.Error("accepted an ambiguous release tag")
			}
			if trace := f.read(t, "trace"); strings.Contains(trace, " pull ") || strings.Contains(trace, "rmi ") || strings.Contains(trace, "tag ") {
				t.Error("changed an unverified tag", trace)
			}
			f.check(t, "tags/latest", "old")
		})
	}
}
