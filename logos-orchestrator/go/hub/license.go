package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

const fileLimit = 1048576

var licenseName = regexp.MustCompile(`(?i)^(licen[cs]e|copying|community-license-agreement)(\.[a-z0-9]+)?$`)
var policyName = regexp.MustCompile(`(?i)^(use[_-]?policy|acceptable[_-]?use[_-]?policy|acceptable[_-]?use|policy|aup)\.[a-z0-9]+$`)

type license struct {
	Repo       string  `json:"hf_repo_id"`
	ID         *string `json:"license_id"`
	File       *string `json:"license_file"`
	Text       *string `json:"license_text"`
	PolicyFile *string `json:"use_policy_file"`
	PolicyText *string `json:"use_policy_text"`
	Error      *string `json:"error"`
}

func (a API) license(ctx context.Context, id string) license {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	result := license{Repo: id}
	if e := a.readLicense(ctx, &result); e != nil {
		detail := a.describe(ctx, e).detail
		return license{Repo: id, Error: &detail}
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"license id", result.ID}, {"license file name", result.File}, {"license text", result.Text},
		{"use policy file name", result.PolicyFile}, {"use policy text", result.PolicyText},
	} {
		if field.value != nil && strings.ContainsRune(*field.value, 0) {
			detail := "The fetched " + field.name + " contains a NUL byte and cannot be stored."
			return license{Repo: id, Error: &detail}
		}
	}
	return result
}

func (a API) metadata(ctx context.Context, route string, target any) error {
	res, e := a.get(ctx, route, false)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(target)
}
func fileRank(s string) int {
	name := strings.ToLower(path.Base(s))
	if strings.HasPrefix(name, "licen") {
		return 0
	}
	if strings.HasPrefix(name, "community-license") {
		return 1
	}
	return 2
}

func (a API) readLicense(ctx context.Context, l *license) error {
	if !valid(l.Repo) {
		return &hubError{detail: invalidID}
	}
	api := "/api/models/" + l.Repo
	var card struct {
		CardData struct{ License json.RawMessage }
	}
	if e := a.metadata(ctx, api, &card); e != nil {
		return e
	}
	if raw := card.CardData.License; len(raw) > 0 && string(raw) != "null" {
		var id string
		var ids []string
		if json.Unmarshal(raw, &id) == nil {
			l.ID = &id
		} else if json.Unmarshal(raw, &ids) == nil && len(ids) > 0 {
			s := strings.Join(ids, " OR ")
			l.ID = &s
		}
	}
	for _, ref := range []string{"main", "master"} {
		var entries []struct{ Type, Path string }
		e := a.metadata(ctx, api+"/tree/"+ref, &entries)
		var failure *hubError
		if errors.As(e, &failure) && failure.status == 404 {
			continue
		}
		if e != nil {
			return e
		}
		for _, entry := range entries {
			name := path.Base(entry.Path)
			if entry.Type != "file" || path.Clean(entry.Path) != entry.Path || strings.HasPrefix(entry.Path, "/") || strings.HasPrefix(entry.Path, "../") {
				continue
			}
			if licenseName.MatchString(name) && (l.File == nil || fileRank(entry.Path) < fileRank(*l.File) || fileRank(entry.Path) == fileRank(*l.File) && entry.Path < *l.File) {
				l.File = &entry.Path
			}
			if policyName.MatchString(name) && (l.PolicyFile == nil || entry.Path < *l.PolicyFile) {
				l.PolicyFile = &entry.Path
			}
		}
		for _, doc := range []struct {
			file  *string
			text  **string
			label string
		}{
			{l.File, &l.Text, "License file"}, {l.PolicyFile, &l.PolicyText, "Use policy file"},
		} {
			if doc.file == nil {
				continue
			}
			parts := strings.Split(*doc.file, "/")
			for i, part := range parts {
				parts[i] = url.PathEscape(part)
			}
			res, e := a.get(ctx, "/"+l.Repo+"/resolve/"+ref+"/"+strings.Join(parts, "/"), true)
			if e != nil {
				return e
			}
			data, e := io.ReadAll(io.LimitReader(res.Body, fileLimit+1))
			res.Body.Close()
			if e != nil {
				return e
			}
			if len(data) > fileLimit {
				return &hubError{detail: fmt.Sprintf("%s is larger than %d bytes and was not fetched.", doc.label, fileLimit)}
			}
			s := string([]rune(string(data)))
			*doc.text = &s
		}
		break
	}
	return nil
}
