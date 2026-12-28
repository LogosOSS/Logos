// Package hub implements the operator's repository reachability and license checks.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"logos.local/orchestrator/identity"
)

const (
	invalidID   = "Not a valid Hugging Face repository id."
	gated       = "Repository access requires an authorized HF_TOKEN."
	invisible   = "Repository does not exist or is not visible to the configured HF_TOKEN."
	unavailable = "Hugging Face Hub could not be reached."
)

var repoID = regexp.MustCompile(`^(?:[\pL\pN_](?:[\pL\pN_.-]*[\pL\pN_])?/)?[\pL\pN_](?:[\pL\pN_.-]*[\pL\pN_])?$`)

type API struct {
	Endpoint, Token, Secret string
	Timeout                 time.Duration
}

func FromEnvironment(secret string) API {
	sec, _ := strconv.ParseFloat(os.Getenv("LOGOS_HF_REACHABILITY_TIMEOUT_S"), 64)
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec <= 0 || sec >= float64(math.MaxInt64)/float64(time.Second) {
		sec = 15
	}
	endpoint := strings.TrimRight(os.Getenv("HF_ENDPOINT"), "/")
	if endpoint == "" {
		endpoint = "https://huggingface.co"
	}
	return API{endpoint, strings.TrimSpace(os.Getenv("HF_TOKEN")), secret, time.Duration(sec * float64(time.Second))}
}

func (a API) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/hf_reachability", a.handle)
	mux.HandleFunc("POST /internal/hf_license", a.handle)
}

func (a API) handle(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, a.Secret, "Internal endpoint disabled") {
		return
	}
	var body struct {
		Repo string `json:"hf_repo_id"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.Repo == "" || utf8.RuneCountInString(body.Repo) > 200 {
		identity.PublicError(w, 422, "hf_repo_id must contain between 1 and 200 characters")
		return
	}
	id := strings.TrimSpace(body.Repo)
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/internal/hf_license" {
		_ = json.NewEncoder(w).Encode(a.license(r.Context(), id))
	} else {
		_ = json.NewEncoder(w).Encode(a.reachability(r.Context(), id))
	}
}

func valid(id string) bool {
	name := id[strings.LastIndexByte(id, '/')+1:]
	return repoID.MatchString(id) && utf8.RuneCountInString(name) <= 96 && !strings.Contains(id, "--") && !strings.Contains(id, "..") && !strings.HasSuffix(id, ".git")
}

type hubError struct {
	detail string
	code   string
	status int
}

func (e *hubError) Error() string { return e.detail }

func (a API) get(ctx context.Context, path string, files bool) (*http.Response, error) {
	req, e := http.NewRequestWithContext(ctx, "GET", a.Endpoint+path, nil)
	if e != nil {
		return nil, e
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.Token)
	}
	client := http.Client{Timeout: a.Timeout, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if !files {
			return http.ErrUseLastResponse
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if next.URL.Host != req.URL.Host || next.URL.Scheme != req.URL.Scheme {
			next.Header.Del("Authorization")
		}
		return nil
	}}
	res, e := client.Do(req)
	if e != nil {
		return nil, e
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	res.Body.Close()
	err := &hubError{status: res.StatusCode, detail: unavailable}
	switch {
	case res.Header.Get("X-Error-Code") == "GatedRepo":
		err.code, err.detail = "model-gated", gated
	case res.StatusCode == 401 || res.StatusCode == 404 || res.Header.Get("X-Error-Code") == "RepoNotFound":
		err.code, err.detail = "model-not-found-or-unauthorized", invisible
	}
	return nil, err
}

func (a API) describe(ctx context.Context, e error) *hubError {
	var failure *hubError
	if errors.As(e, &failure) {
		return failure
	}
	var slow net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &hubError{detail: "Hugging Face Hub did not answer within 60s."}
	}
	if errors.As(e, &slow) && slow.Timeout() {
		return &hubError{detail: fmt.Sprintf("Hugging Face Hub did not answer within %gs.", a.Timeout.Seconds())}
	}
	return &hubError{detail: unavailable}
}

func (a API) reachability(ctx context.Context, id string) map[string]any {
	result := map[string]any{"hf_repo_id": id, "status": "reachable", "reason_code": nil, "detail": nil}
	var failure *hubError
	if !valid(id) {
		failure = &hubError{detail: invalidID, code: "invalid-repo-id"}
	} else {
		res, e := a.get(ctx, "/api/models/"+id+"/auth-check", false)
		if e != nil {
			failure = a.describe(ctx, e)
		} else {
			res.Body.Close()
		}
	}
	if failure != nil {
		result["status"], result["detail"] = "unknown", failure.detail
		if failure.code != "" {
			result["status"], result["reason_code"] = "rejected", failure.code
		}
	}
	result["checked_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	return result
}
