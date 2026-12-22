// Package prompts supplies the environment notes shared by Core and the worker.
package prompts

import (
	_ "embed"
	"encoding/json"
	"strings"
)

//go:embed repository_notes.json
var definitions []byte

//go:embed repository_environment.txt
var repository string

//go:embed environment_notes.txt
var environment string

//go:embed review_output.txt
var reviewOutput string

func ReviewOutput() string { return strings.TrimSpace(reviewOutput) }

var notes struct{ Offline, Hosts, Unrestricted, Cache, Read, Comment, Close string }

func init() {
	if err := json.Unmarshal(definitions, &notes); err != nil {
		panic(err)
	}
}
func DefaultEnvironment() string { return strings.TrimSpace(environment) }

func RepositoryEnvironment() string { return strings.TrimSpace(repository) }

func RepositoryNotes(hosts []string, unrestricted, comments, sandboxed bool) string {
	network := notes.Offline
	if unrestricted {
		network = notes.Unrestricted
	} else if len(hosts) > 0 {
		network = strings.ReplaceAll(notes.Hosts, "{hosts}", strings.Join(hosts, ", "))
	}
	parts := []string{RepositoryEnvironment(), network}
	if sandboxed {
		broker := notes.Read
		if comments {
			broker = notes.Comment
		}
		parts = append(parts, notes.Cache, broker, notes.Close)
	}
	return strings.Join(parts, "\n")
}
