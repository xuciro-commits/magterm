package sqlite

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
)

func TestPuregoSQLiteDriver(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE parent(id TEXT PRIMARY KEY, ok INTEGER NOT NULL);
		CREATE TABLE child(id TEXT PRIMARY KEY REFERENCES parent(id) ON DELETE CASCADE, raw BLOB NOT NULL, empty BLOB NOT NULL);
		CREATE TRIGGER t_parent AFTER DELETE ON parent BEGIN INSERT INTO parent VALUES('sentinel', 0); END;
	`)
	if err != nil {
		t.Fatal("multi-statement DDL + trigger:", err)
	}

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("INSERT INTO parent(id, ok) VALUES(?, ?)", "p1", true); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("INSERT INTO child(id, raw, empty) VALUES(?, ?, ?)", "p1", []byte{0, 255, 42}, []byte{}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var okVal bool
	var raw, empty []byte
	if err = db.QueryRow("SELECT p.ok, c.raw, c.empty FROM parent p JOIN child c ON c.id=p.id WHERE p.id=?", "p1").Scan(&okVal, &raw, &empty); err != nil {
		t.Fatal(err)
	}
	if !okVal || len(raw) != 3 || raw[1] != 255 || empty == nil || len(empty) != 0 {
		t.Fatalf("unexpected row: ok=%v raw=%v empty=%v", okVal, raw, empty)
	}

	u := &url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro&_pragma=query_only(1)"}
	roDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer roDB.Close()
	var cnt int
	if err = roDB.QueryRow("SELECT count(*) FROM parent").Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("ro count=%d err=%v", cnt, err)
	}
	if _, err = roDB.Exec("DELETE FROM parent"); err == nil {
		t.Fatal("expected read-only error on mode=ro")
	}
}
