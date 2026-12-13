package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestBatchLookupsRespectTeamUserAndKeyOwnership(t *testing.T) {
	g := Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	type ownedFile struct {
		id              string
		key, team, user int
	}
	files := []ownedFile{
		{"file-team-one", 11, 100, 41}, {"file-team-two", 12, 200, 42},
		{"file-user-one", 11, 0, 41}, {"file-user-two", 12, 0, 42},
		{"file-key-one", 11, 0, 0}, {"file-key-two", 12, 0, 0},
	}
	for _, f := range files {
		_, err := g.db.ExecContext(ctx, `INSERT INTO batch_objects(kind,execution,upstream_id,api_key_id,team_id,user_id,status)
			VALUES('file','logos',$1,$2,nullif($3::int,0),nullif($4::int,0),'batch')`, f.id, f.key, f.team, f.user)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		key     gatewayKey
		visible []string
	}{
		{gatewayKey{id: 12, team: 100, user: 42}, []string{"file-team-one"}},
		{gatewayKey{id: 12, team: 200, user: 42}, []string{"file-team-two"}},
		{gatewayKey{id: 12, team: 0, user: 41}, []string{"file-user-one"}},
		{gatewayKey{id: 11, team: 0, user: 42}, []string{"file-user-two"}},
		{gatewayKey{id: 11}, []string{"file-key-one", "file-user-one"}},
		{gatewayKey{id: 12}, []string{"file-key-two", "file-user-two"}},
	} {
		w := httptest.NewRecorder()
		if err := g.listBatch(w, ctx, tc.key, "file"); err != nil {
			t.Fatal(err)
		}
		var page struct{ Data []struct{ ID string } }
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range page.Data {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, tc.visible) {
			t.Fatalf("key %+v listed %v, want %v", tc.key, ids, tc.visible)
		}
		for _, file := range files {
			_, err := g.ownedBatch(ctx, tc.key, "file", file.id)
			if slices.Contains(tc.visible, file.id) {
				if err != nil {
					t.Fatalf("lookup of listed file %s failed: %v", file.id, err)
				}
			} else {
				var denied *batchError
				if !errors.As(err, &denied) || denied.status != 404 {
					t.Fatalf("lookup outside ownership returned %v", err)
				}
			}
		}
	}
}
