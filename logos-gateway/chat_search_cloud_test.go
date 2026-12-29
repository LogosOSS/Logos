package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An exact deployment lookup is the only additional SQL needed by the relay fixture.
type searchChatDB struct{ priceStub }

func (d *searchChatDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (*searchChatDB) Prepare(q string) (driver.Stmt, error) {
	if q != exactDeploymentQuery {
		return nil, fmt.Errorf("unexpected deployment query")
	}
	return &searchChatStatement{}, nil
}

type searchChatStatement struct{ authDB }

func (*searchChatStatement) NumInput() int { return 2 }
func (*searchChatStatement) Query(args []driver.Value) (driver.Rows, error) {
	if args[0] != int64(1) || args[1] != "example-chat" {
		return nil, fmt.Errorf("unexpected deployment arguments")
	}
	return &searchChatDeployment{}, nil
}

type searchChatDeployment struct{ sent bool }

func (*searchChatDeployment) Columns() []string { return make([]string, 14) }
func (*searchChatDeployment) Close() error      { return nil }
func (r *searchChatDeployment) Next(row []driver.Value) error {
	if r.sent {
		return io.EOF
	}
	copy(row, []driver.Value{int64(1), "example-chat", int64(2), "cloud", "openai", "https://provider.test", nil,
		"Authorization", "Bearer {}", "CLOUD_IN_EU_BY_US_PROVIDER", "fixture-provider", []byte("[]"), "example", int64(0)})
	r.sent = true
	return nil
}

func TestSearchChatNamedCloud(t *testing.T) {
	for _, status := range []int{200, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			stub := &searchChatDB{}
			db := sql.OpenDB(stub)
			defer db.Close()
			stmt, err := db.Prepare(exactDeploymentQuery)
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.Close()
			a := newAdmission(db, "")
			a.config.reservation = 0
			a.snapshots.ttl = time.Hour
			a.snapshots.entries[budgetKey{scope: "limit-key", id: 1}] = &budgetEntry{loaded: time.Now()}
			a.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Hour)})
			g := Gateway{db: db, admission: a, exactDeployments: stmt}
			turns, lookups := 0, 0
			mockSearchTransport(t, func(r *http.Request) (*http.Response, error) {
				lookups++
				if r.Header.Get("Authorization") != "" || r.URL.Query().Get("q") != "Go & Python" {
					t.Error("wrong query or credentials sent to search")
				}
				return searchHTTPReply(200, searchPage), nil
			})
			g.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				turns++
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				turn := decodeDoc(raw)
				if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer fixture-provider" || turn["model"] != "example-chat" {
					t.Error("wrong model, provider request path or credentials")
				}
				reply := searchChatToolReply(testSearchCall)
				if status == 429 {
					reply = `{"error":{"message":"provider busy"}}`
				} else if turns == 1 {
					if turn["stream"] != false || !strings.Contains(compactValue(turn["tools"]), chatSearchName) {
						t.Error("missing non-streaming search turn")
					}
				} else {
					if !strings.Contains(compactValue(turn["messages"]), "Original description") {
						t.Error("missing tool result")
					}
					reply = testChatAnswer
				}
				res := searchHTTPReply(status, strings.ReplaceAll(reply, "logos-v-test", "example-chat"))
				res.Header.Set("Content-Type", "application/json")
				return res, nil
			})
			body := []byte(`{"model":"example-chat","messages":[{"role":"user","content":"Find the docs"}]}`)
			r := httptest.NewRequest("POST", testSearchChatPath, nil)
			r.Header.Set("Authorization", "Bearer fixture-caller")
			w := httptest.NewRecorder()
			g.serveSearchChat(w, r, gatewayKey{id: 1}, admissionPolicy{}, body, time.Now())
			want, text := 2, "Final answer"
			if status == 429 {
				want, text = 1, "provider busy"
			}
			if w.Code != status || !strings.Contains(w.Body.String(), text) || turns != want || lookups != want-1 || stub.reservations != want || stub.settlements != want {
				t.Fatalf("got %d %s, turns=%d searches=%d reservations=%d settlements=%d", w.Code, w.Body, turns, lookups, stub.reservations, stub.settlements)
			}
		})
	}
}
