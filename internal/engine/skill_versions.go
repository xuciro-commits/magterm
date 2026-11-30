package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const skillHistoryLimit = 5

type SkillVersion struct {
	Revision   int64           `json:"revision"`
	Entry      SkillEntry      `json:"entry"`
	Source     *ResourceOrigin `json:"source,omitempty"`
	ArchivedAt int64           `json:"archived_at"`
}

func (s *Store) SkillHistory(p Principal, id string) ([]SkillVersion, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT revision,manifest,source_meta,archived_at FROM skill_history WHERE skill_id=? ORDER BY revision DESC", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []SkillVersion{}
	for rows.Next() {
		var v SkillVersion
		var raw, origin string
		if e = rows.Scan(&v.Revision, &raw, &origin, &v.ArchivedAt); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(raw), &v.Entry); e != nil {
			return nil, e
		}
		v.Source = decodeResourceOrigin(origin)
		out = append(out, v)
	}
	return out, rows.Err()
}
func skillSnapshot(tx *sql.Tx, id string, entry SkillEntry) (SkillImport, error) {
	name, _ := entry.Frontmatter["name"].(string)
	in := SkillImport{Folder: name, Files: map[string][]byte{}}
	rows, e := tx.Query("SELECT uri,data FROM skill_files WHERE skill_id=?", id)
	if e != nil {
		return in, e
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		var data []byte
		if e = rows.Scan(&uri, &data); e != nil {
			return in, e
		}
		u, e := url.Parse(uri)
		if e != nil {
			return in, e
		}
		parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 3)
		if len(parts) != 3 || parts[1] != name {
			return in, errors.New("invalid stored skill URI")
		}
		in.Files[parts[2]] = data
	}
	if e = rows.Err(); e != nil {
		return in, e
	}
	if len(in.Files) != len(entry.Resources) {
		return in, errors.New("incomplete stored skill")
	}
	return in, nil
}

// A new revision always gets fresh URIs; rollback copies old bytes into a new
// revision, never resurrects old URI or grant. Imported source identity stays
// attached; directory-uploaded skills cannot silently overwrite a tracked source.
func (s *Store) UpdateSkill(p Principal, id string, revision int64, in SkillImport) error {
	return s.replaceSkill(p, id, revision, &in, nil, 0)
}
func (s *Store) UpdateDiscoveredSkill(p Principal, id string, revision int64, in SkillImport, origin ResourceOrigin) error {
	return s.replaceSkill(p, id, revision, &in, &origin, 0)
}
func (s *Store) RollbackSkill(p Principal, id string, revision, target int64) error {
	if target <= 0 || target >= revision {
		return errors.New("invalid historical revision")
	}
	return s.replaceSkill(p, id, revision, nil, nil, target)
}
func (s *Store) replaceSkill(p Principal, id string, revision int64, in *SkillImport, origin *ResourceOrigin, target int64) error {
	if !p.Admin {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var current int64
	var enabled, builtin bool
	var manifest, sourceKey, sourceMeta string
	e = tx.QueryRow("SELECT revision,enabled,builtin,manifest,source_key,source_meta FROM skill_entries WHERE id=?", id).Scan(&current, &enabled, &builtin, &manifest, &sourceKey, &sourceMeta)
	if errors.Is(e, sql.ErrNoRows) {
		return ErrNotFound
	}
	if e != nil {
		return e
	}
	if enabled || builtin || current != revision {
		return errors.New("disable non-builtin skill and refresh revision before changing")
	}
	var old SkillEntry
	if e = json.Unmarshal([]byte(manifest), &old); e != nil {
		return e
	}
	oldInput, e := skillSnapshot(tx, id, old)
	if e != nil {
		return e
	}
	if target > 0 {
		var raw []byte
		var meta string
		if e = tx.QueryRow("SELECT payload,source_meta FROM skill_history WHERE skill_id=? AND revision=?", id, target).Scan(&raw, &meta); e != nil {
			return e
		}
		var restored SkillImport
		if e = json.Unmarshal(raw, &restored); e != nil {
			return e
		}
		in = &restored
		origin = decodeResourceOrigin(meta)
	} else if origin == nil && sourceKey != "" {
		return errors.New("update tracked skill from resource discovery")
	}
	if in == nil || in.Folder != oldInput.Folder {
		return errors.New("skill name must remain unchanged")
	}
	key, meta, e := resourceOriginFields(origin)
	if e != nil {
		return e
	}
	if key != sourceKey {
		return errors.New("source identity changed")
	}
	entry, files, e := buildSkill(fmt.Sprintf("%s-r%d", id, revision+1), *in)
	if e != nil {
		return e
	}
	raw, e := json.Marshal(entry)
	if e != nil {
		return e
	}
	snapshot, e := json.Marshal(oldInput)
	if e != nil {
		return e
	}
	r, e := tx.Exec("UPDATE skill_entries SET uri=?,manifest=?,source_meta=?,revision=revision+1 WHERE id=? AND revision=? AND enabled=0 AND builtin=0", entry.URI, string(raw), meta, id, revision)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return errors.New("skill changed; refresh")
	}
	if _, e = tx.Exec("INSERT INTO skill_history(skill_id,revision,manifest,source_meta,payload,archived_at) VALUES(?,?,?,?,?,?)", id, revision, manifest, sourceMeta, snapshot, time.Now().UnixMilli()); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM skill_files WHERE skill_id=?", id); e != nil {
		return e
	}
	for _, f := range files {
		if _, e = tx.Exec("INSERT INTO skill_files(skill_id,uri,mime,data) VALUES(?,?,?,?)", id, f.URI, f.MIMEType, f.Data); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("DELETE FROM skill_grants WHERE skill_id=?", id); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM skill_history WHERE skill_id=? AND revision NOT IN (SELECT revision FROM skill_history WHERE skill_id=? ORDER BY revision DESC LIMIT ?)", id, id, skillHistoryLimit); e != nil {
		return e
	}
	action := "skill.update"
	if target > 0 {
		action = "skill.rollback"
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, action, fmt.Sprintf("%s/r%d", id, revision+1)); e != nil {
		return e
	}
	return tx.Commit()
}
