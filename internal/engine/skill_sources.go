package engine

import (
	"encoding/json"
	"net/url"
	"strings"
)

// SkillSource describes a locally installed skill, not a second permission or execution model.
type SkillSource struct {
	Package    string `json:"package,omitempty"`
	Repository string `json:"repository,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Path       string `json:"path,omitempty"`
	Hash       string `json:"hash,omitempty"`
	Missing    bool   `json:"missing,omitempty"`
}

// SyncSkillSource attaches provenance to an exact existing snapshot or replaces
// its contents in place, retaining ID, enabled state and grants.
func (s *Store) SyncSkillSource(p Principal, id string, in SkillImport, source SkillSource) (bool, error) {
	if !p.Admin {
		return false, ErrDenied
	}
	entry, files, e := buildSkill(id, in)
	if e != nil {
		return false, e
	}
	raw, e := json.Marshal(entry)
	if e != nil {
		return false, e
	}
	meta, e := json.Marshal(source)
	if e != nil {
		return false, e
	}
	var preOld, preMeta string
	if e = s.DB.QueryRow("SELECT manifest,source_meta FROM skill_entries WHERE id=? AND builtin=0", id).Scan(&preOld, &preMeta); e != nil {
		return false, e
	}
	if preOld == string(raw) && preMeta == string(meta) {
		return false, nil
	}
	if preMeta == "" && preOld != string(raw) {
		return false, nil
	}
	if preMeta != "" {
		var previous SkillSource
		if json.Unmarshal([]byte(preMeta), &previous) != nil || previous.Path != source.Path || (previous.Package != "" && previous.Package != source.Package) {
			return false, nil
		}
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	var old, oldMeta string
	if e = tx.QueryRow("SELECT manifest,source_meta FROM skill_entries WHERE id=? AND builtin=0", id).Scan(&old, &oldMeta); e != nil {
		return false, e
	}
	changed := old != string(raw)
	if oldMeta == "" && changed {
		return false, nil
	}
	if oldMeta != "" {
		var previous SkillSource
		if json.Unmarshal([]byte(oldMeta), &previous) != nil || previous.Path != source.Path || (previous.Package != "" && previous.Package != source.Package) {
			return false, nil
		}
	}
	if !changed && oldMeta == string(meta) {
		return false, nil
	}
	if _, e = tx.Exec("UPDATE skill_entries SET source_key=?,source_meta=?,manifest=?,revision=revision+? WHERE id=?", source.Package, string(meta), string(raw), boolInt(changed), id); e != nil {
		return false, e
	}
	if changed {
		if _, e = tx.Exec("DELETE FROM skill_files WHERE skill_id=?", id); e != nil {
			return false, e
		}
		for _, f := range files {
			if _, e = tx.Exec("INSERT INTO skill_files(skill_id,uri,mime,data) VALUES(?,?,?,?)", id, f.URI, f.MIMEType, f.Data); e != nil {
				return false, e
			}
		}
	}
	return changed, tx.Commit()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// A package-wide operation uses the same persisted per-skill enabled state.
func (s *Store) SetSkillPackageEnabled(p Principal, pkg string, enabled bool) error {
	if !p.Admin {
		return ErrDenied
	}
	if pkg == "" {
		return ErrNotFound
	}
	r, e := s.DB.Exec("UPDATE skill_entries SET enabled=? WHERE source_key=? AND builtin=0", enabled, pkg)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return s.Audit(p.Name, "skill.package.enabled", pkg)
}

// Mark a removed host installation without deleting the retained snapshot.
func (s *Store) MarkSkillSourceMissing(p Principal, id string, source SkillSource) error {
	if !p.Admin {
		return ErrDenied
	}
	source.Missing = true
	raw, e := json.Marshal(source)
	if e != nil {
		return e
	}
	_, e = s.DB.Exec("UPDATE skill_entries SET source_meta=? WHERE id=? AND builtin=0", string(raw), id)
	return e
}

// Remove only snapshots whose original installations are gone. Live
// installations are owned by the host package manager, not by Magterm.
func (s *Store) RemoveMissingSkillPackage(p Principal, pkg string) (int64, error) {
	if !p.Admin {
		return 0, ErrDenied
	}
	if pkg == "" {
		return 0, ErrNotFound
	}
	r, e := s.DB.Exec("DELETE FROM skill_entries WHERE source_key=? AND builtin=0 AND json_extract(source_meta,'$.missing')=1", pkg)
	if e != nil {
		return 0, e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return 0, e
	}
	return n, s.Audit(p.Name, "skill.package.remove_missing", pkg)
}

// Assign all members atomically, respecting live client identity.
func (s *Store) SetSkillPackageGrant(p Principal, pkg, actor string, on bool) error {
	if !p.Admin {
		return ErrDenied
	}
	if pkg == "" {
		return ErrNotFound
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var n int
	if e = tx.QueryRow("SELECT count(*) FROM skill_entries WHERE source_key=? AND builtin=0", pkg).Scan(&n); e != nil {
		return e
	}
	if n == 0 {
		return ErrNotFound
	}
	if on {
		if e = tx.QueryRow("SELECT count(*) FROM clients WHERE name=? AND revoked=0", actor).Scan(&n); e != nil {
			return e
		}
		if n == 0 {
			return ErrNotFound
		}
		_, e = tx.Exec("INSERT OR IGNORE INTO skill_grants(skill_id,actor) SELECT id,? FROM skill_entries WHERE source_key=? AND builtin=0", actor, pkg)
	} else {
		_, e = tx.Exec("DELETE FROM skill_grants WHERE actor=? AND skill_id IN (SELECT id FROM skill_entries WHERE source_key=? AND builtin=0)", actor, pkg)
	}
	if e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	return s.Audit(p.Name, "skill.package.grant", pkg+"/"+actor)
}

// Inherit uniform package choices when a later install adds a member.
func (s *Store) SkillPackageDefaults(pkg string) (bool, []string, bool, error) {
	if pkg == "" {
		return true, nil, false, nil
	}
	var n, enabled int
	e := s.DB.QueryRow("SELECT count(*),coalesce(sum(enabled),0) FROM skill_entries WHERE source_key=? AND builtin=0", pkg).Scan(&n, &enabled)
	if e != nil || n == 0 {
		return true, nil, false, e
	}
	rows, e := s.DB.Query("SELECT actor FROM skill_grants WHERE skill_id IN (SELECT id FROM skill_entries WHERE source_key=? AND builtin=0) GROUP BY actor HAVING count(*)=?", pkg, n)
	if e != nil {
		return false, nil, true, e
	}
	defer rows.Close()
	actors := []string{}
	for rows.Next() {
		var a string
		if e = rows.Scan(&a); e != nil {
			return false, nil, true, e
		}
		actors = append(actors, a)
	}
	return enabled == n, actors, true, rows.Err()
}

// Resolve a normalized ../sibling/file URI only within the same installed
// package and the caller's currently authorized skill set.
func (s *Store) resolveSkillSibling(p Principal, raw string) (string, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "skill" || u.Host != "gateway" || u.RawQuery != "" || u.Fragment != "" {
		return "", ErrNotFound
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) < 3 {
		return "", ErrNotFound
	}
	views, e := s.SkillViews(p)
	if e != nil {
		return "", e
	}
	pkg := ""
	for _, v := range views {
		if v.ID == parts[0] {
			pkg = v.Source.Package
			break
		}
	}
	if pkg == "" {
		return "", ErrNotFound
	}
	for _, v := range views {
		if v.Source.Package != pkg || v.Entry.Frontmatter["name"] != parts[1] {
			continue
		}
		target := skillURI(v.ID, parts[1], strings.Join(parts[2:], "/"))
		for _, r := range v.Entry.Resources {
			if r.URI == target {
				return target, nil
			}
		}
	}
	return "", ErrNotFound
}
