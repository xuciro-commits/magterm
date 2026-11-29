package engine

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

//go:embed skills/computer-use/SKILL.md
var computerUseSkill []byte

const skillMaxFiles = 512
const skillMaxBytes = 16 << 20

// Keep a single read within the existing 8 MiB gateway JSON transport.
const skillMaxFile = 4 << 20

var skillNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type SkillResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}
type SkillEntry struct {
	URI         string          `json:"uri"`
	Frontmatter map[string]any  `json:"frontmatter"`
	Resources   []SkillResource `json:"resources"`
}
type SkillView struct {
	ID      string     `json:"id"`
	Entry   SkillEntry `json:"entry"`
	Enabled bool       `json:"enabled"`
	Builtin bool       `json:"builtin"`
	Agents  []string   `json:"agents"`
}
type SkillFile struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType"`
	Data     []byte `json:"data"`
}
type SkillImport struct {
	Folder string            `json:"folder"`
	Files  map[string][]byte `json:"files"`
}

func skillFrontmatter(b []byte) (map[string]any, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("SKILL.md must be UTF-8")
	}
	// Split on actual delimiter lines; preserve all YAML fields.
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	if len(lines) < 3 || lines[0] != "---" {
		return nil, errors.New("SKILL.md requires YAML frontmatter")
	}
	end := 0
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end == 0 {
		return nil, errors.New("unterminated SKILL.md frontmatter")
	}
	front := strings.Join(lines[1:end], "\n")
	if len(front) > 64<<10 {
		return nil, errors.New("skill frontmatter exceeds 64 KiB")
	}
	var fm map[string]any
	if e := yaml.Unmarshal([]byte(front), &fm); e != nil {
		return nil, e
	}
	name, _ := fm["name"].(string)
	desc, _ := fm["description"].(string)
	if len(name) > 64 || !skillNameRE.MatchString(name) || strings.TrimSpace(desc) == "" || utf8.RuneCountInString(desc) > 1024 {
		return nil, errors.New("invalid skill name or description")
	}
	if _, e := json.Marshal(fm); e != nil {
		return nil, errors.New("frontmatter must be representable as JSON")
	}
	return fm, nil
}
func skillURI(id, name, file string) string {
	parts := strings.Split(file, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "skill://gateway/" + id + "/" + name + "/" + strings.Join(parts, "/")
}
func buildSkill(id string, in SkillImport) (SkillEntry, []SkillFile, error) {
	fm, e := skillFrontmatter(in.Files["SKILL.md"])
	if e != nil {
		return SkillEntry{}, nil, e
	}
	name := fm["name"].(string)
	if name != in.Folder {
		return SkillEntry{}, nil, errors.New("folder name must match skill name")
	}
	if len(in.Files) > skillMaxFiles {
		return SkillEntry{}, nil, errors.New("too many skill files")
	}
	entry := SkillEntry{URI: skillURI(id, name, "SKILL.md"), Frontmatter: fm, Resources: []SkillResource{}}
	names := make([]string, 0, len(in.Files))
	for n := range in.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	total := 0
	files := []SkillFile{}
	for _, n := range names {
		if len(n) > 512 || !utf8.ValidString(n) || strings.ContainsAny(n, "\\\x00\r\n") || path.Clean(n) != n || strings.HasPrefix(n, "/") || n == "." || n == ".." || strings.HasPrefix(n, "../") {
			return SkillEntry{}, nil, errors.New("invalid skill file path")
		}
		for _, part := range strings.Split(n, "/") {
			if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
				return SkillEntry{}, nil, errors.New("hidden or unsafe skill file path")
			}
		}
		b := in.Files[n]
		if b == nil {
			b = []byte{}
		}
		total += len(b)
		if len(b) > skillMaxFile || total > skillMaxBytes {
			return SkillEntry{}, nil, errors.New("skill exceeds file or total size limit")
		}
		u := skillURI(id, name, n)
		h := sha256.Sum256(b)
		entry.Resources = append(entry.Resources, SkillResource{u, "sha256:" + hex.EncodeToString(h[:]), len(b)})
		mt := mime.TypeByExtension(path.Ext(n))
		if strings.HasSuffix(n, ".md") {
			mt = "text/markdown"
		}
		if mt == "" {
			mt = http.DetectContentType(b)
		}
		files = append(files, SkillFile{u, mt, b})
	}
	return entry, files, nil
}
func (s *Store) saveSkill(id string, in SkillImport, builtin bool) error {
	entry, files, e := buildSkill(id, in)
	if e != nil {
		return e
	}
	raw, e := json.Marshal(entry)
	if e != nil {
		return e
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("INSERT INTO skill_entries(id,uri,manifest,enabled,builtin) VALUES(?,?,?,?,?)", id, entry.URI, string(raw), builtin, builtin); e != nil {
		return e
	}
	for _, f := range files {
		if _, e = tx.Exec("INSERT INTO skill_files(skill_id,uri,mime,data) VALUES(?,?,?,?)", id, f.URI, f.MIMEType, f.Data); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (s *Store) ensureBuiltinSkill() error {
	var exists int
	e := s.DB.QueryRow("SELECT count(*) FROM skill_entries WHERE id='builtin-computer-use'").Scan(&exists)
	if e != nil {
		return e
	}
	if exists == 0 {
		return s.saveSkill("builtin-computer-use", SkillImport{Folder: "computer-use", Files: map[string][]byte{"SKILL.md": computerUseSkill}}, true)
	}
	entry, files, e := buildSkill("builtin-computer-use", SkillImport{Folder: "computer-use", Files: map[string][]byte{"SKILL.md": computerUseSkill}})
	if e != nil {
		return e
	}
	raw, e := json.Marshal(entry)
	if e != nil {
		return e
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("UPDATE skill_entries SET uri=?, manifest=? WHERE id='builtin-computer-use' AND builtin=1", entry.URI, string(raw)); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM skill_files WHERE skill_id='builtin-computer-use'"); e != nil {
		return e
	}
	for _, f := range files {
		if _, e = tx.Exec("INSERT INTO skill_files(skill_id,uri,mime,data) VALUES('builtin-computer-use',?,?,?)", f.URI, f.MIMEType, f.Data); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (s *Store) ImportSkill(p Principal, in SkillImport) (string, error) {
	if !p.Admin {
		return "", ErrDenied
	}
	id, e := Random(12)
	if e != nil {
		return "", e
	}
	if e = s.saveSkill(id, in, false); e != nil {
		return "", e
	}
	return id, s.Audit(p.Name, "skill.import", id)
}
func (s *Store) SkillViews(p Principal) ([]SkillView, error) {
	// Every non-admin lookup checks live identity; never rely on a session's
	// old grant after revocation. Built-in guidance grants no execution rights.
	if !p.Admin {
		if _, e := s.CurrentCapabilityPrincipal(p); e != nil {
			return nil, e
		}
	}
	q := "SELECT id,manifest,enabled,builtin FROM skill_entries"
	args := []any{}
	if !p.Admin {
		q += " WHERE enabled=1 AND EXISTS(SELECT 1 FROM skill_grants g WHERE g.skill_id=skill_entries.id AND g.actor=?)"
		args = append(args, p.Name)
	}
	q += " ORDER BY id"
	rows, e := s.DB.Query(q, args...)
	if e != nil {
		return nil, e
	}
	out := []SkillView{}
	for rows.Next() {
		var v SkillView
		var b string
		if e = rows.Scan(&v.ID, &b, &v.Enabled, &v.Builtin); e != nil {
			rows.Close()
			return nil, e
		}
		dec := json.NewDecoder(strings.NewReader(b))
		dec.UseNumber()
		if e = dec.Decode(&v.Entry); e != nil {
			rows.Close()
			return nil, e
		}
		v.Agents = []string{}
		out = append(out, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	if p.Admin {
		rs, e := s.DB.Query("SELECT skill_id,actor FROM skill_grants ORDER BY actor")
		if e != nil {
			return nil, e
		}
		defer rs.Close()
		for rs.Next() {
			var id, a string
			if e = rs.Scan(&id, &a); e != nil {
				return nil, e
			}
			for i := range out {
				if out[i].ID == id {
					out[i].Agents = append(out[i].Agents, a)
					break
				}
			}
		}
		if e = rs.Err(); e != nil {
			return nil, e
		}
	}
	return out, nil
}
func (s *Store) SetSkillEnabled(p Principal, id string, enabled bool) error {
	if !p.Admin {
		return ErrDenied
	}
	r, e := s.DB.Exec("UPDATE skill_entries SET enabled=? WHERE id=?", enabled, id)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return s.Audit(p.Name, "skill.enabled", id)
}
func (s *Store) SetSkillGrant(p Principal, id, actor string, on bool) error {
	if !p.Admin {
		return ErrDenied
	}
	if on {
		r, e := s.DB.Exec("INSERT OR IGNORE INTO skill_grants(skill_id,actor) SELECT s.id,c.name FROM skill_entries s JOIN clients c ON c.name=? AND c.revoked=0 WHERE s.id=?", actor, id)
		if e != nil {
			return e
		}
		n, _ := r.RowsAffected()
		if n == 0 {
			var has int
			_ = s.DB.QueryRow("SELECT count(*) FROM skill_grants WHERE skill_id=? AND actor=?", id, actor).Scan(&has)
			if has == 0 {
				return ErrNotFound
			}
		}
	} else {
		if _, e := s.DB.Exec("DELETE FROM skill_grants WHERE skill_id=? AND actor=?", id, actor); e != nil {
			return e
		}
	}
	return s.Audit(p.Name, "skill.grant", id+"/"+actor)
}
func (s *Store) DeleteSkill(p Principal, id string) error {
	if !p.Admin {
		return ErrDenied
	}
	r, e := s.DB.Exec("DELETE FROM skill_entries WHERE id=? AND builtin=0", id)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrDenied
	}
	return s.Audit(p.Name, "skill.delete", id)
}
func (s *Store) ReadSkillFile(p Principal, uri string) (SkillFile, error) {
	if !p.Admin {
		if _, e := s.CurrentCapabilityPrincipal(p); e != nil {
			return SkillFile{}, e
		}
	}
	q := "SELECT f.uri,f.mime,f.data FROM skill_files f JOIN skill_entries s ON s.id=f.skill_id WHERE f.uri=?"
	args := []any{uri}
	if !p.Admin {
		q += " AND s.enabled=1 AND EXISTS(SELECT 1 FROM skill_grants g JOIN clients c ON c.name=g.actor AND c.revoked=0 WHERE g.skill_id=s.id AND g.actor=?)"
		args = append(args, p.Name)
	}
	var f SkillFile
	e := s.DB.QueryRow(q, args...).Scan(&f.URI, &f.MIMEType, &f.Data)
	if errors.Is(e, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, e
}

// Exact immutable bytes are used for all reads, including binary assets.
func (f SkillFile) IsText() bool {
	return utf8.Valid(f.Data) && !bytes.ContainsRune(f.Data, 0) && (strings.HasPrefix(f.MIMEType, "text/") || strings.Contains(f.MIMEType, "json") || strings.Contains(f.MIMEType, "xml"))
}
