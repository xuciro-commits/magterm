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
	"sort"
	"strings"
	"unicode/utf8"
)

//go:embed skills/computer-use/SKILL.md
var computerUseSkill []byte

//go:embed skills/agent-browser/SKILL.md
var browserUseSkill []byte

//go:embed skills/magterm-setup/SKILL.md
var magtermSetupSkill []byte

const skillMaxFiles = 512
const skillMaxBytes = 16 << 20

const skillMaxFile = 4 << 20

var skillNameRE = asciiMatcher(func(s string) bool {
	if len(s) == 0 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	prevDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' {
			if prevDash {
				return false
			}
			prevDash = true
			continue
		}
		prevDash = false
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
})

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
	Revision int64       `json:"revision"`
	Source   SkillSource `json:"source"`
	ID       string      `json:"id"`
	Entry    SkillEntry  `json:"entry"`
	Enabled  bool        `json:"enabled"`
	Builtin  bool        `json:"builtin"`
	Agents   []string    `json:"agents"`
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
	fm, e := parseSimpleYAMLMap(front)
	if e != nil {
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
	for _, x := range []struct {
		name string
		data []byte
	}{
		{"computer-use", computerUseSkill}, {"agent-browser", browserUseSkill}, {"magterm-setup", magtermSetupSkill},
	} {
		if e := s.ensureBuiltinSkillEntry("builtin-"+x.name, SkillImport{Folder: x.name, Files: map[string][]byte{"SKILL.md": x.data}}); e != nil {
			return e
		}
	}
	return nil
}
func (s *Store) ensureBuiltinSkillEntry(id string, in SkillImport) error {
	var exists int
	e := s.DB.QueryRow("SELECT count(*) FROM skill_entries WHERE id=?", id).Scan(&exists)
	if e != nil {
		return e
	}
	if exists == 0 {
		return s.saveSkill(id, in, true)
	}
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
	if _, e = tx.Exec("UPDATE skill_entries SET uri=?, revision=revision+CASE WHEN manifest<>? THEN 1 ELSE 0 END, manifest=? WHERE id=? AND builtin=1", entry.URI, string(raw), string(raw), id); e != nil {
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
func PreviewSkill(in SkillImport) (SkillEntry, error) {
	e, _, err := buildSkill("preview", in)
	return e, err
}

type SkillCatalogEntry struct {
	URI, Name, Description string
}

// SkillCatalogStamp rechecks the live visible set without decoding manifests.
// It is a cache key, not an authorization token; enabled/grant changes alter
// membership immediately, and metadata edits alter the revision.
func (s *Store) SkillCatalogStamp(p Principal) (string, int, error) {
	if !p.Admin {
		fresh, e := s.CurrentPrincipal(p)
		if e != nil {
			return "", 0, e
		}
		p = fresh
	}
	q := "SELECT id,revision FROM skill_entries WHERE enabled=1"
	var args []any
	if !p.Admin {
		q += " AND EXISTS(SELECT 1 FROM skill_grants g WHERE g.skill_id=skill_entries.id AND g.actor=?)"
		args = append(args, p.Name)
	}
	var raw string
	var count int
	e := s.DB.QueryRow("SELECT coalesce(group_concat(id||':'||revision,','),''),count(*) FROM ("+q+" ORDER BY id LIMIT 2049)", args...).Scan(&raw, &count)
	if e != nil {
		return "", 0, e
	}
	if count > 2048 {
		return "", count, nil
	}
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:]), count, nil
}

func (s *Store) SkillCatalog(p Principal, uri string) ([]SkillCatalogEntry, error) {
	if !p.Admin {
		if _, err := s.CurrentPrincipal(p); err != nil {
			return nil, err
		}
	}
	q := "SELECT json_extract(manifest,'$.uri'),json_extract(manifest,'$.frontmatter.name'),json_extract(manifest,'$.frontmatter.description') FROM skill_entries WHERE enabled=1"
	var args []any
	if !p.Admin {
		q += " AND EXISTS(SELECT 1 FROM skill_grants g WHERE g.skill_id=skill_entries.id AND g.actor=?)"
		args = append(args, p.Name)
	}
	if uri != "" {
		q += " AND json_extract(manifest,'$.uri')=?"
		args = append(args, uri)
	}
	rows, err := s.DB.Query(q+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SkillCatalogEntry
	for rows.Next() {
		var v SkillCatalogEntry
		if err := rows.Scan(&v.URI, &v.Name, &v.Description); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) SkillViews(p Principal) ([]SkillView, error) {
	if !p.Admin {
		if _, e := s.CurrentPrincipal(p); e != nil {
			return nil, e
		}
	}
	q := "SELECT id,manifest,enabled,builtin,revision,source_meta FROM skill_entries"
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
		var b, source string
		if e = rows.Scan(&v.ID, &b, &v.Enabled, &v.Builtin, &v.Revision, &source); e != nil {
			rows.Close()
			return nil, e
		}
		dec := json.NewDecoder(strings.NewReader(b))
		dec.UseNumber()
		if e = dec.Decode(&v.Entry); e != nil {
			rows.Close()
			return nil, e
		}
		_ = json.Unmarshal([]byte(source), &v.Source)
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
		if _, e := s.CurrentPrincipal(p); e != nil {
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
		resolved, err := s.resolveSkillSibling(p, uri)
		if err != nil || resolved == uri {
			return f, ErrNotFound
		}
		return s.ReadSkillFile(p, resolved)
	}
	return f, e
}

func (f SkillFile) IsText() bool {
	return utf8.Valid(f.Data) && !bytes.ContainsRune(f.Data, 0) && (strings.HasPrefix(f.MIMEType, "text/") || strings.Contains(f.MIMEType, "json") || strings.Contains(f.MIMEType, "xml"))
}

func parseYAMLScalar(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "~" || s == "null" {
		return nil, nil
	}
	if strings.HasPrefix(s, "\"") {
		if !strings.HasSuffix(s, "\"") || len(s) < 2 {
			return nil, errors.New("unclosed double quote in YAML")
		}
		var out string
		if e := json.Unmarshal([]byte(s), &out); e != nil {
			return nil, e
		}
		return out, nil
	}
	if strings.HasPrefix(s, "'") {
		if !strings.HasSuffix(s, "'") || len(s) < 2 {
			return nil, errors.New("unclosed single quote in YAML")
		}
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	if s == "true" {
		return true, nil
	}
	if s == "false" {
		return false, nil
	}
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		var v any
		if e := json.Unmarshal([]byte(s), &v); e != nil {
			return nil, e
		}
		return v, nil
	}
	return s, nil
}

func parseSimpleYAMLMap(src string) (map[string]any, error) {
	out := map[string]any{}
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			i++
			continue
		}
		if strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") {
			return nil, errors.New("unexpected indentation in YAML frontmatter")
		}
		colon := strings.IndexByte(raw, ':')
		if colon <= 0 {
			return nil, errors.New("invalid YAML key-value line")
		}
		key := strings.TrimSpace(raw[:colon])
		rest := strings.TrimSpace(raw[colon+1:])
		i++
		if rest == "|" || rest == ">" || rest == "|-" || rest == ">-" {
			fold := strings.HasPrefix(rest, ">")
			var block []string
			baseIndent := 0
			for i < len(lines) {
				nl := lines[i]
				if strings.TrimSpace(nl) == "" {
					block = append(block, "")
					i++
					continue
				}
				ind := len(nl) - len(strings.TrimLeft(nl, " "))
				if ind == 0 {
					break
				}
				if baseIndent == 0 {
					baseIndent = ind
				}
				cut := min(ind, baseIndent)
				block = append(block, nl[cut:])
				i++
			}
			sep := "\n"
			if fold {
				sep = " "
			}
			out[key] = strings.TrimSpace(strings.Join(block, sep))
			continue
		}
		if rest != "" {
			val, err := parseYAMLScalar(rest)
			if err != nil {
				return nil, err
			}
			out[key] = val
			continue
		}
		var subLines []string
		for i < len(lines) {
			nl := lines[i]
			t := strings.TrimSpace(nl)
			if t == "" || strings.HasPrefix(t, "#") {
				i++
				continue
			}
			if !strings.HasPrefix(nl, " ") && !strings.HasPrefix(nl, "\t") {
				break
			}
			subLines = append(subLines, nl)
			i++
		}
		if len(subLines) == 0 {
			out[key] = nil
			continue
		}
		first := strings.TrimSpace(subLines[0])
		if strings.HasPrefix(first, "- ") || first == "-" {
			var arr []any
			for _, sl := range subLines {
				st := strings.TrimSpace(sl)
				if !strings.HasPrefix(st, "-") {
					return nil, errors.New("mixed list and map in YAML")
				}
				v, err := parseYAMLScalar(strings.TrimSpace(st[1:]))
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			out[key] = arr
		} else {
			subMap := map[string]any{}
			for _, sl := range subLines {
				st := strings.TrimSpace(sl)
				sc := strings.IndexByte(st, ':')
				if sc <= 0 {
					return nil, errors.New("invalid nested YAML entry")
				}
				v, err := parseYAMLScalar(st[sc+1:])
				if err != nil {
					return nil, err
				}
				subMap[strings.TrimSpace(st[:sc])] = v
			}
			out[key] = subMap
		}
	}
	return out, nil
}
