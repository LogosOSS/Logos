package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

func decryptCheckout(encoded string) (string, bool) {
	raw := strings.TrimSpace(os.Getenv("LOGOS_REPO_CREDENTIALS_KEY"))
	var key []byte
	if raw != "" {
		var err error
		key, err = base64.StdEncoding.DecodeString(raw)
		if err != nil {
			key, err = base64.URLEncoding.DecodeString(raw)
		}
		if err != nil || len(key) != 32 {
			return "", false
		}
	} else if strings.EqualFold(os.Getenv("LOGOS_REPO_CREDENTIALS_DEV_FALLBACK"), "true") {
		// This opt-in development fixture matches the webservice's RepoCredentialCrypto.
		dev := sha256.Sum256([]byte("logos-dev-repo-credentials-key-do-not-use-in-prod"))
		key = dev[:]
	} else {
		return "", false
	}
	encrypted, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", false
	}
	aead, err := cipher.NewGCM(block)
	if err != nil || len(encrypted) < aead.NonceSize()+aead.Overhead() {
		return "", false
	}
	split := aead.NonceSize()
	plain, err := aead.Open(nil, encrypted[:split], encrypted[split:], nil)
	if err != nil || !utf8.Valid(plain) {
		return "", false
	}
	return string(plain), true
}
func (d database) checkoutKey(ctx context.Context, worker string, id int64, fleet bool) (json.RawMessage, error) {
	var encrypted *string
	kind := "analysis"
	var team *int64
	if fleet {
		kind = "security-fleet"
		if id, err := strconv.ParseInt(os.Getenv("LOGOS_AGENT_SECURITY_INGEST_TEAM_ID"), 10, 64); err == nil && id > 0 {
			team = &id
		}
	}
	err := d.QueryRowContext(ctx, `
		SELECT (
			SELECT c.encrypted_private_key
			FROM team_repository_credentials c JOIN team_repositories link ON link.id=c.team_repository_id
			WHERE link.id=s.team_repository_id AND lower(link.repo_slug)=lower(s.repo_slug)
			  AND s.status='starting' AND s.no_push AND s.trigger_kind=$3
			  AND NOT starts_with(coalesce(s.error,''),'cancel_requested:')
			  AND ($3='analysis' OR (link.team_id=$4 AND NOT EXISTS (
				  SELECT 1 FROM team_repositories other WHERE other.team_id=$4 AND other.id<>link.id
			  )))
			  AND coalesce(s.repo_slug,'')<>'' AND c.revoked_at IS NULL
			  AND coalesce(c.encrypted_private_key,'')<>'' LIMIT 1
		)
		FROM agent_sessions s WHERE s.id=$1 AND s.worker_id=$2`, id, worker, kind, team).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotAssigned
	}
	if err != nil {
		return nil, err
	}
	if encrypted != nil {
		if plain, ok := decryptCheckout(*encrypted); ok {
			return json.Marshal(plain)
		}
	}
	return json.RawMessage("null"), nil
}
