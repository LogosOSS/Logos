package credentials

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestPythonScopedCredentials(t *testing.T) {
	b, err := os.ReadFile("testdata/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var py struct{ Agent, Batch string }
	if err := json.Unmarshal(b, &py); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	const secret = "reference-test-secret"
	generatedAgent, err := IssueAgent(17, secret, now)
	if err != nil {
		t.Fatal(err)
	}
	generatedBatch, err := IssueBatch(17, secret, now, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{py.Agent, generatedAgent} {
		if key, ok := VerifyAgent(agent, secret, now); !ok || key != 17 {
			t.Fatal("agent key", key, ok)
		}
		if _, ok := VerifyAgent(agent, secret, now.Add(-time.Second)); ok {
			t.Fatal("future token")
		}
		if _, ok := VerifyAgent(agent, secret, now.Add(time.Minute)); ok {
			t.Fatal("expired token")
		}
		if _, ok := VerifyBatch(agent, secret, now); ok {
			t.Fatal("wrong audience")
		}
		if _, ok := VerifyAgent(agent, secret+"2", now); ok {
			t.Fatal("wrong signature")
		}
	}
	for _, batch := range []string{py.Batch, generatedBatch} {
		if key, ok := VerifyBatch(batch, secret, now); !ok || key != 17 {
			t.Fatal("batch key", key, ok)
		}
		if _, ok := VerifyBatch(batch, secret, now.Add(5*time.Minute)); ok {
			t.Fatal("expired batch")
		}
		if _, ok := VerifyAgent(batch, secret, now); ok {
			t.Fatal("wrong scope")
		}
	}
	if _, err := IssueAgent(17, "", now); err == nil {
		t.Fatal("empty secret")
	}
	if _, err := IssueBatch(0, secret, now, time.Second); err == nil {
		t.Fatal("invalid id")
	}
}
