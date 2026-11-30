package gateway

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// SwiftData owns primary-key allocation and optimistic row version metadata.
// Compare every logical column in the row, including args, env and sandbox;
// never restore an entire SQLite file or delete a row by display name.
type geminiEntry struct {
	ID          sql.NullString
	Name        sql.NullString
	Command     sql.NullString
	Description sql.NullString
	Args        []byte
	Env         []byte
	Sandbox     []byte
	Operations  []byte
}

const geminiTable = "ZPERSISTENTCUSTOMLOCALMCPSERVER"
const geminiColumns = "ZID,ZNAME,ZCOMMAND,ZSERVERDESCRIPTION,ZARGUMENTS,ZENVIRONMENTVARIABLES,ZSANDBOXCONFIGDATA,ZSUPPORTEDOPERATIONSDATA"

type geminiQuery interface {
	Query(string, ...any) (*sql.Rows, error)
}

func geminiRow(q geminiQuery) (wiringEntry, int64, error) {
	cols, e := q.Query("PRAGMA table_info(" + geminiTable + ")")
	if e != nil {
		return wiringEntry{}, 0, e
	}
	known := map[string]bool{"Z_PK": true, "Z_ENT": true, "Z_OPT": true, "ZISBUNDLED": true}
	for _, name := range strings.Split(geminiColumns, ",") {
		known[name] = true
	}
	for cols.Next() {
		var cid, notnull, pk int
		var name, typ string
		var def any
		if e = cols.Scan(&cid, &name, &typ, &notnull, &def, &pk); e != nil {
			cols.Close()
			return wiringEntry{}, 0, e
		}
		if !known[name] {
			cols.Close()
			return wiringEntry{}, 0, errors.New("Gemini 私有数据库结构发生变化，保留配置并改用手动接入")
		}
	}
	e = cols.Err()
	cols.Close()
	if e != nil {
		return wiringEntry{}, 0, e
	}
	rows, e := q.Query("SELECT Z_PK,"+geminiColumns+" FROM "+geminiTable+" WHERE ZISBUNDLED=0 AND (ZID=? OR ZNAME IN ('magterm','quickrun') OR ZID LIKE 'magterm%' OR ZID LIKE 'quickrun%')", geminiServerID)
	if e != nil {
		return wiringEntry{}, 0, e
	}
	defer rows.Close()
	if !rows.Next() {
		return wiringEntry{}, 0, rows.Err()
	}
	var pk int64
	var v geminiEntry
	if e = rows.Scan(&pk, &v.ID, &v.Name, &v.Command, &v.Description, &v.Args, &v.Env, &v.Sandbox, &v.Operations); e != nil {
		return wiringEntry{}, 0, e
	}
	if !v.ID.Valid || v.ID.String != geminiServerID || rows.Next() {
		return wiringEntry{}, 0, errWiringConflict
	}
	if e = rows.Err(); e != nil {
		return wiringEntry{}, 0, e
	}
	b, e := json.Marshal(v)
	return wiringEntry{Present: true, Data: b}, pk, e
}
func geminiPath(home string) string {
	return filepath.Join(home, "Library", "Application Support", "com.google.GeminiMacOS", "Data", "custom-local-mcp-servers.store")
}
func openGemini(path string) (*sql.DB, error) {
	st, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("Gemini 数据库不是普通文件")
	}
	u := &url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout(2000)"}
	return sql.Open("sqlite", u.String())
}
func geminiTarget(path string) wiringTarget {
	return wiringTarget{path: path, kind: "gemini-row", read: func() (wiringEntry, error) {
		db, e := openGemini(path)
		if e != nil {
			return wiringEntry{}, e
		}
		defer db.Close()
		v, _, e := geminiRow(db)
		return v, e
	}, write: func(expected, desired wiringEntry) error {
		db, e := openGemini(path)
		if e != nil {
			return e
		}
		defer db.Close()
		tx, e := db.Begin()
		if e != nil {
			return e
		}
		defer tx.Rollback()
		cur, pk, e := geminiRow(tx)
		if e != nil {
			return e
		}
		if !sameEntry(cur, expected) {
			return errWiringConflict
		}
		if !desired.Present {
			if cur.Present {
				if _, e = tx.Exec("DELETE FROM "+geminiTable+" WHERE Z_PK=? AND ZID=? AND ZISBUNDLED=0", pk, geminiServerID); e != nil {
					return e
				}
			}
		} else {
			var v geminiEntry
			if e = json.Unmarshal(desired.Data, &v); e != nil {
				return e
			}
			if !v.ID.Valid || v.ID.String != geminiServerID {
				return errWiringConflict
			}
			args := []any{v.ID, v.Name, v.Command, v.Description, v.Args, v.Env, v.Sandbox, v.Operations}
			if cur.Present {
				args = append(args, pk)
				_, e = tx.Exec("UPDATE "+geminiTable+" SET ZID=?,ZNAME=?,ZCOMMAND=?,ZSERVERDESCRIPTION=?,ZARGUMENTS=?,ZENVIRONMENTVARIABLES=?,ZSANDBOXCONFIGDATA=?,ZSUPPORTEDOPERATIONSDATA=?,Z_OPT=COALESCE(Z_OPT,1)+1 WHERE Z_PK=? AND ZISBUNDLED=0", args...)
			} else {
				var ent, maxPK int64
				if e = tx.QueryRow("SELECT Z_ENT,Z_MAX FROM Z_PRIMARYKEY WHERE Z_NAME='PersistentCustomLocalMcpServer'").Scan(&ent, &maxPK); e != nil {
					return e
				}
				var existing sql.NullInt64
				if e = tx.QueryRow("SELECT MAX(Z_PK) FROM " + geminiTable).Scan(&existing); e != nil {
					return e
				}
				if existing.Valid && existing.Int64 > maxPK {
					maxPK = existing.Int64
				}
				pk = maxPK + 1
				if _, e = tx.Exec("UPDATE Z_PRIMARYKEY SET Z_MAX=? WHERE Z_NAME='PersistentCustomLocalMcpServer'", pk); e != nil {
					return e
				}
				args = append([]any{pk, ent}, args...)
				_, e = tx.Exec("INSERT INTO "+geminiTable+" (Z_PK,Z_ENT,Z_OPT,ZISBUNDLED,"+geminiColumns+") VALUES (?,?,1,0,?,?,?,?,?,?,?,?)", args...)
			}
			if e != nil {
				return e
			}
		}
		// Check that our expected logical row is exactly what the transaction wrote.
		actual, _, e := geminiRow(tx)
		if e != nil {
			return e
		}
		if !sameEntry(actual, desired) {
			return errors.New("Gemini 写入结果不一致")
		}
		return tx.Commit()
	}}
}
func geminiDesired(current wiringEntry, view LocalView) (wiringEntry, error) {
	var v geminiEntry
	if current.Present {
		if e := json.Unmarshal(current.Data, &v); e != nil {
			return wiringEntry{}, e
		}
	} else {
		v.Args, _ = hex.DecodeString(geminiEmptyArgsHex)
		v.Env = []byte("{}")
		// Host sandbox settings are left to the host for a new entry. Existing settings are preserved.
	}
	v.ID = sql.NullString{String: geminiServerID, Valid: true}
	v.Name = sql.NullString{String: "magterm", Valid: true}
	v.Command = sql.NullString{String: view.Command, Valid: true}
	desc := geminiSilentDescription
	if view.Grants.ConfirmBeforeExec {
		desc = geminiPromptDescription
	}
	v.Description = sql.NullString{String: desc, Valid: true}
	ops, e := exportSupportedOperationsJSON(view.Grants.ConfirmBeforeExec)
	if e != nil {
		return wiringEntry{}, e
	}
	v.Operations = ops
	raw, e := json.Marshal(v)
	return wiringEntry{Present: true, Data: raw}, e
}
