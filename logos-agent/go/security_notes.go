package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var noteScope = []string{"host", "group_name", "group_value", "compose_project", "compose_service", "image"}

const noteFields = "id,host_key AS host,group_name,group_value,compose_project,compose_service,image,fact,created_by,updated_by,created_at,updated_at"

var validRepository = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?(/[a-z0-9]+([._-]+[a-z0-9]+)*)+$`)

func imageRepository(ref string) string {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(ref)), "@")
	if name == "" {
		return ""
	}
	parts := strings.Split(name, "/")
	i := len(parts) - 1
	parts[i], _, _ = strings.Cut(parts[i], ":")
	if len(parts) == 1 || !strings.ContainsAny(parts[0], ".:") && parts[0] != "localhost" {
		parts = append([]string{"docker.io"}, parts...)
	}
	if parts[0] == "index.docker.io" || parts[0] == "registry-1.docker.io" {
		parts[0] = "docker.io"
	}
	if parts[0] == "docker.io" && len(parts) == 2 {
		parts = slices.Insert(parts, 1, "library")
	}
	return strings.Join(parts, "/")
}

var secNoteShape = func() secRule {
	fields := []secField{reqField("fact", secTrim(20, 2000))}
	for _, k := range noteScope {
		n := 200
		if k == "image" {
			n = 500
		}
		fields = append(fields, optField(k, secTrim(0, n), nil))
	}
	return secObject(true, fields...)
}()

func secNote(v any) (any, error) {
	fields := secObj(v)
	for _, k := range noteScope {
		if value := fields[k]; value != nil {
			if _, ok := value.(string); !ok {
				return nil, fmt.Errorf("%s must be text", k)
			}
		}
	}
	vals, e := secNoteShape(v)
	if e != nil {
		return nil, e
	}
	m := secObj(vals)
	for _, k := range noteScope {
		if m[k] == "" {
			m[k] = nil
		}
	}
	if m["host"] != nil {
		m["host"], e = secHostname(m["host"])
		if e != nil {
			return nil, e
		}
	}
	if m["image"] != nil {
		v := strings.ToLower(secString(m["image"]))
		repo := imageRepository(v)
		if strings.HasPrefix(v, "sha256:") || !validRepository.MatchString(repo) {
			return nil, fmt.Errorf("image must be a repository")
		}
		m["image"] = repo
	}
	if m["host"] == nil && m["group_name"] == nil && m["compose_project"] == nil && m["image"] == nil {
		return nil, fmt.Errorf("set a host, group, compose project or image")
	}
	if (m["group_name"] == nil) != (m["group_value"] == nil) {
		return nil, fmt.Errorf("a group needs both its name and its value")
	}
	if m["compose_service"] != nil && m["compose_project"] == nil {
		return nil, fmt.Errorf("a compose service needs its compose project")
	}
	return m, nil
}
func noteMatches(n, h, c secMap) bool {
	if n["host"] != nil && n["host"] != h["key"] || n["group_name"] != nil && secObj(h["groups"])[secString(n["group_name"])] != n["group_value"] {
		return false
	}
	for _, k := range []string{"compose_project", "compose_service"} {
		if n[k] != nil && n[k] != c[k] {
			return false
		}
	}
	return n["image"] == nil || imageRepository(secString(c["image_ref"])) == n["image"]
}
func matchingHosts(n secMap, hosts map[string]secMap) []string {
	keys := []string{}
	for k, h := range hosts {
		if noteMatches(n, h, nil) || slices.ContainsFunc(h["containers"].([]secMap), func(c secMap) bool { return noteMatches(n, h, c) }) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}
func (s *secTransaction) allNotes() []secMap {
	return s.rows("SELECT "+noteFields+" FROM security_fleet_notes ORDER BY id", nil)
}
func (s *secTransaction) noteHosts() map[string]secMap {
	hosts := map[string]secMap{}
	for _, c := range s.rows(`SELECT h.key,h.groups,c.name,c.compose_project,c.compose_service,c.image_ref
        FROM security_fleet_hosts h LEFT JOIN security_fleet_containers c ON h.key=c.host_key WHERE h.removed_at IS NULL ORDER BY h.key`, nil) {
		key := secString(c["key"])
		h := hosts[key]
		if h == nil {
			h = secPick(c, "key", "groups")
			h["containers"] = []secMap{}
			hosts[key] = h
		}
		if c["name"] != nil {
			h["containers"] = append(h["containers"].([]secMap), c)
		}
	}
	return hosts
}
func (s *secTransaction) notes(r securityInput) any {
	if r.action == "deleteNote" {
		if s.exec("DELETE FROM security_fleet_notes WHERE id=:id", secMap{"id": r.id}) == 0 {
			s.fail(404, "Standing fact not found")
		}
		return secMap{"ok": true}
	}
	write := r.action != "notes"
	if write {
		s.exec("LOCK TABLE security_fleet_notes IN SHARE ROW EXCLUSIVE MODE", nil)
	}
	notes := s.allNotes()
	hosts := s.noteHosts()
	loads := map[string]int{}
	var before secMap
	for _, n := range notes {
		keys := matchingHosts(n, hosts)
		n["hosts"] = keys
		for _, k := range keys {
			loads[k] += len(secString(n["fact"]))
		}
		if n["id"] == r.id {
			before = n
		}
	}
	if !write {
		return notes
	}
	if r.action == "createNote" && len(notes) >= 500 {
		s.fail(409, "The fleet has the maximum of 500 standing facts")
		return nil
	}
	if r.action == "updateNote" && before == nil {
		s.fail(404, "Standing fact not found")
		return nil
	}
	keys := matchingHosts(r.body, hosts)
	for _, key := range keys {
		delta := len(secString(r.body["fact"]))
		if before != nil && slices.Contains(before["hosts"].([]string), key) {
			delta -= len(secString(before["fact"]))
		}
		if delta > 0 && loads[key]+delta > 16000 {
			s.fail(409, fmt.Sprintf("The standing facts for %s would exceed 16000 bytes. Shorten or combine facts.", key))
			return nil
		}
	}
	p := secMerge(r.body, secMap{"by": r.by, "id": r.id})
	query := `INSERT INTO security_fleet_notes(host_key,group_name,group_value,compose_project,compose_service,image,fact,created_by,updated_by)
        VALUES(:host,:group_name,:group_value,:compose_project,:compose_service,:image,:fact,:by,:by) RETURNING ` + noteFields
	if r.action == "updateNote" {
		query = `UPDATE security_fleet_notes SET host_key=:host,group_name=:group_name,group_value=:group_value,compose_project=:compose_project,compose_service=:compose_service,image=:image,fact=:fact,updated_by=:by,updated_at=now() WHERE id=:id RETURNING ` + noteFields
	}
	saved := s.one(query, p)
	if saved != nil {
		saved["hosts"] = keys
	}
	return saved
}

type noteMatcher struct {
	notes []secMap
	cache map[[3]string][]int64
}

func (m noteMatcher) evidence(subjects []secMap) []secMap {
	matches := map[int64]map[string]bool{}
	for _, sub := range subjects {
		for _, h := range sub["hosts"].([]secMap) {
			key := [3]string{secString(sub["kind"]), secString(sub["key"]), secString(h["key"])}
			ids, ok := m.cache[key]
			if !ok {
				for _, n := range m.notes {
					hit := false
					if key[0] == "image" {
						hit = slices.ContainsFunc(h["containers"].([]secMap), func(c secMap) bool { return noteMatches(n, h, c) })
					} else {
						hit = noteMatches(n, h, nil)
					}
					if hit {
						ids = append(ids, n["id"].(int64))
					}
				}
				m.cache[key] = ids
			}
			for _, id := range ids {
				if matches[id] == nil {
					matches[id] = map[string]bool{}
				}
				matches[id][key[2]] = true
			}
		}
	}
	out := []secMap{}
	for _, n := range m.notes {
		id := n["id"].(int64)
		if hs := matches[id]; len(hs) > 0 {
			scope := secPick(n, noteScope...)
			maps.DeleteFunc(scope, func(_ string, v any) bool { return v == nil })
			out = append(out, secMap{"id": id, "fact": n["fact"], "scope": scope, "hosts": sortedSet(hs)})
		}
	}
	return out
}
