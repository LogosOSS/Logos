package main

import (
	"errors"
	"testing"
)

const checkoutFixtureKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
const checkoutFixtureValue = "AAECAwQFBgcICQoLNHu4b62AtnLuYePuwp1YDuy481GeD/F9mVlUT0p0zmkssP7ITVo="

func TestCheckoutCredentialsRequireAnAuthenticCiphertext(t *testing.T) {
	t.Setenv("LOGOS_REPO_CREDENTIALS_KEY", checkoutFixtureKey)
	t.Setenv("LOGOS_REPO_CREDENTIALS_DEV_FALLBACK", "false")
	value, ok := decryptCheckout(checkoutFixtureValue)
	if !ok || value != "synthetic test content" {
		t.Fatal("valid Python AES-GCM fixture rejected")
	}
	for _, bad := range []string{"", "!", "dGlueQ==", "B" + checkoutFixtureValue[1:]} {
		if _, ok := decryptCheckout(bad); ok {
			t.Fatal("invalid encrypted fixture accepted")
		}
	}
	t.Setenv("LOGOS_REPO_CREDENTIALS_KEY", "")
	if _, ok := decryptCheckout(checkoutFixtureValue); ok {
		t.Fatal("opened without encryption key")
	}
	t.Setenv("LOGOS_REPO_CREDENTIALS_KEY", "wrong")
	if _, ok := decryptCheckout(checkoutFixtureValue); ok {
		t.Fatal("invalid configured key accepted")
	}
}
func testCheckoutSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("LOGOS_REPO_CREDENTIALS_KEY", checkoutFixtureKey)
	if _, err := d.Exec(`CREATE TEMP TABLE team_repository_credentials(team_repository_id bigint,encrypted_private_key text,revoked_at timestamptz);
 UPDATE agent_sessions SET status='starting',trigger_kind='analysis',no_push=true,repo_slug='Owner/Project',team_repository_id=1 WHERE id=163`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("INSERT INTO team_repository_credentials VALUES(1,$1,NULL)", checkoutFixtureValue); err != nil {
		t.Fatal(err)
	}
	read := func(owner string, want string) {
		t.Helper()
		r, err := d.workerRead(ctx, owner, "analysis_checkout_key", map[string]any{"session_id": "163"})
		if want == "" {
			if !errors.Is(err, errNotAssigned) {
				t.Fatal(err)
			}
		} else if err != nil || string(r) != want {
			t.Fatal(string(r), err)
		}
	}
	read("other", "")
	read("worker", `"synthetic test content"`)
	for _, test := range []struct {
		change string
		want   string
	}{{"UPDATE agent_sessions SET status='running' WHERE id=163", "null"}, {"UPDATE agent_sessions SET status='starting',no_push=false WHERE id=163", "null"}, {"UPDATE agent_sessions SET no_push=true WHERE id=163", `"synthetic test content"`}, {"UPDATE team_repositories SET repo_slug='different/repository' WHERE id=1", "null"}, {"UPDATE team_repositories SET repo_slug='OWNer/Project' WHERE id=1", `"synthetic test content"`}, {"UPDATE team_repository_credentials SET revoked_at=now()", "null"}} {
		if _, err := d.Exec(test.change); err != nil {
			t.Fatal(err)
		}
		read("worker", test.want)
	}
}
