package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	sqliteOK        = 0
	sqliteRow       = 100
	sqliteDone      = 101
	sqliteInteger   = 1
	sqliteFloat     = 2
	sqliteText      = 3
	sqliteBlob      = 4
	sqliteNull      = 5
	openReadOnly    = 0x00000001
	openReadWrite   = 0x00000002
	openCreate      = 0x00000004
	openMemory      = 0x00000080
	openFullMutex   = 0x00010000
	sqliteTransient = ^uintptr(0)
)

var (
	loadOnce sync.Once
	loadErr  error

	fnOpenV2          func(filename *byte, ppDb *uintptr, flags int32, zVfs uintptr) int32
	fnCloseV2         func(db uintptr) int32
	fnBusyTimeout     func(db uintptr, ms int32) int32
	fnExec            func(db uintptr, sql *byte, cb uintptr, arg uintptr, errmsg **byte) int32
	fnFree            func(ptr *byte)
	fnErrmsg          func(db uintptr) *byte
	fnErrstr          func(rc int32) *byte
	fnPrepareV2       func(db uintptr, zSql *byte, nByte int32, ppStmt *uintptr, pzTail **byte) int32
	fnFinalize        func(stmt uintptr) int32
	fnReset           func(stmt uintptr) int32
	fnClearBindings   func(stmt uintptr) int32
	fnStep            func(stmt uintptr) int32
	fnChanges64       func(db uintptr) int64
	fnLastInsertRowid func(db uintptr) int64
	fnBindNull        func(stmt uintptr, idx int32) int32
	fnBindInt64       func(stmt uintptr, idx int32, val int64) int32
	fnBindDouble      func(stmt uintptr, idx int32, val float64) int32
	fnBindText        func(stmt uintptr, idx int32, val *byte, n int32, dtor uintptr) int32
	fnBindBlob        func(stmt uintptr, idx int32, val *byte, n int32, dtor uintptr) int32
	fnBindZeroBlob    func(stmt uintptr, idx int32, n int32) int32
	fnColumnCount     func(stmt uintptr) int32
	fnColumnName      func(stmt uintptr, col int32) *byte
	fnColumnType      func(stmt uintptr, col int32) int32
	fnColumnInt64     func(stmt uintptr, col int32) int64
	fnColumnDouble    func(stmt uintptr, col int32) float64
	fnColumnBlob      func(stmt uintptr, col int32) *byte
	fnColumnText      func(stmt uintptr, col int32) *byte
	fnColumnBytes     func(stmt uintptr, col int32) int32
)

func init() {
	sql.Register("sqlite", &drv{})
}

func candidates() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/usr/lib/libsqlite3.dylib", "libsqlite3.dylib"}
	}
	return []string{"libsqlite3.so.0", "libsqlite3.so", "/lib/x86_64-linux-gnu/libsqlite3.so.0", "/lib/aarch64-linux-gnu/libsqlite3.so.0", "/usr/lib/libsqlite3.so.0"}
}

func ensureLoaded() error {
	loadOnce.Do(func() {
		var lib uintptr
		for _, name := range candidates() {
			h, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
			if err == nil {
				lib = h
				break
			}
			loadErr = err
		}
		if lib == 0 {
			loadErr = fmt.Errorf("sqlite: failed to dlopen system libsqlite3: %w", loadErr)
			return
		}
		loadErr = nil
		purego.RegisterLibFunc(&fnOpenV2, lib, "sqlite3_open_v2")
		purego.RegisterLibFunc(&fnCloseV2, lib, "sqlite3_close_v2")
		purego.RegisterLibFunc(&fnBusyTimeout, lib, "sqlite3_busy_timeout")
		purego.RegisterLibFunc(&fnExec, lib, "sqlite3_exec")
		purego.RegisterLibFunc(&fnFree, lib, "sqlite3_free")
		purego.RegisterLibFunc(&fnErrmsg, lib, "sqlite3_errmsg")
		purego.RegisterLibFunc(&fnErrstr, lib, "sqlite3_errstr")
		purego.RegisterLibFunc(&fnPrepareV2, lib, "sqlite3_prepare_v2")
		purego.RegisterLibFunc(&fnFinalize, lib, "sqlite3_finalize")
		purego.RegisterLibFunc(&fnReset, lib, "sqlite3_reset")
		purego.RegisterLibFunc(&fnClearBindings, lib, "sqlite3_clear_bindings")
		purego.RegisterLibFunc(&fnStep, lib, "sqlite3_step")
		purego.RegisterLibFunc(&fnChanges64, lib, "sqlite3_changes64")
		purego.RegisterLibFunc(&fnLastInsertRowid, lib, "sqlite3_last_insert_rowid")
		purego.RegisterLibFunc(&fnBindNull, lib, "sqlite3_bind_null")
		purego.RegisterLibFunc(&fnBindInt64, lib, "sqlite3_bind_int64")
		purego.RegisterLibFunc(&fnBindDouble, lib, "sqlite3_bind_double")
		purego.RegisterLibFunc(&fnBindText, lib, "sqlite3_bind_text")
		purego.RegisterLibFunc(&fnBindBlob, lib, "sqlite3_bind_blob")
		purego.RegisterLibFunc(&fnBindZeroBlob, lib, "sqlite3_bind_zeroblob")
		purego.RegisterLibFunc(&fnColumnCount, lib, "sqlite3_column_count")
		purego.RegisterLibFunc(&fnColumnName, lib, "sqlite3_column_name")
		purego.RegisterLibFunc(&fnColumnType, lib, "sqlite3_column_type")
		purego.RegisterLibFunc(&fnColumnInt64, lib, "sqlite3_column_int64")
		purego.RegisterLibFunc(&fnColumnDouble, lib, "sqlite3_column_double")
		purego.RegisterLibFunc(&fnColumnBlob, lib, "sqlite3_column_blob")
		purego.RegisterLibFunc(&fnColumnText, lib, "sqlite3_column_text")
		purego.RegisterLibFunc(&fnColumnBytes, lib, "sqlite3_column_bytes")
	})
	return loadErr
}

func cstr(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func gostring(p *byte) string {
	if p == nil {
		return ""
	}
	var n int
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func dbError(db uintptr, rc int32) error {
	if db != 0 {
		if msg := gostring(fnErrmsg(db)); msg != "" {
			return fmt.Errorf("sqlite (%d): %s", rc, msg)
		}
	}
	return fmt.Errorf("sqlite (%d): %s", rc, gostring(fnErrstr(rc)))
}

func parseDSN(dsn string) (path string, flags int32, pragmas []string, err error) {
	flags = openReadWrite | openCreate | openFullMutex
	rawPath := dsn
	var rawQuery string
	if strings.HasPrefix(dsn, "file:") {
		u, uErr := url.Parse(dsn)
		if uErr == nil {
			rawQuery = u.RawQuery
			rawPath = u.Path
			if rawPath == "" {
				rawPath = u.Opaque
			}
		} else if idx := strings.IndexByte(dsn, '?'); idx >= 0 {
			rawPath = strings.TrimPrefix(dsn[:idx], "file:")
			rawQuery = dsn[idx+1:]
		} else {
			rawPath = strings.TrimPrefix(dsn, "file:")
		}
	} else if idx := strings.IndexByte(dsn, '?'); idx >= 0 {
		rawPath = dsn[:idx]
		rawQuery = dsn[idx+1:]
	}
	if rawPath == ":memory:" {
		flags |= openMemory
	}
	if rawQuery != "" {
		q, qErr := url.ParseQuery(rawQuery)
		if qErr != nil {
			return "", 0, nil, qErr
		}
		switch q.Get("mode") {
		case "ro":
			flags = openReadOnly | openFullMutex
		case "rw":
			flags = openReadWrite | openFullMutex
		case "memory":
			flags = openReadWrite | openCreate | openMemory | openFullMutex
		}
		pragmas = append(pragmas, q["_pragma"]...)
	}
	return rawPath, flags, pragmas, nil
}

type drv struct{}

func (d *drv) Open(name string) (driver.Conn, error) {
	if err := ensureLoaded(); err != nil {
		return nil, err
	}
	path, flags, pragmas, err := parseDSN(name)
	if err != nil {
		return nil, err
	}
	cpath := cstr(path)
	var db uintptr
	rc := fnOpenV2(&cpath[0], &db, flags, 0)
	runtime.KeepAlive(cpath)
	if rc != sqliteOK {
		err := dbError(db, rc)
		if db != 0 {
			fnCloseV2(db)
		}
		return nil, err
	}
	c := &conn{db: db, readOnly: (flags & openReadOnly) != 0}
	fnBusyTimeout(db, 5000)
	_ = c.execRaw("PRAGMA cache_size=-512; PRAGMA temp_store=MEMORY; PRAGMA mmap_size=0;")
	for _, p := range pragmas {
		if err := c.execRaw("PRAGMA " + p); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return c, nil
}

type conn struct {
	db       uintptr
	readOnly bool
}

func (c *conn) execRaw(sqlText string) error {
	cs := cstr(sqlText)
	var errPtr *byte
	rc := fnExec(c.db, &cs[0], 0, 0, &errPtr)
	runtime.KeepAlive(cs)
	if rc == sqliteOK {
		return nil
	}
	var msg string
	if errPtr != nil {
		msg = gostring(errPtr)
		fnFree(errPtr)
	}
	if msg != "" {
		return fmt.Errorf("sqlite (%d): %s", rc, msg)
	}
	return dbError(c.db, rc)
}

func (c *conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv.Value == nil {
		return nil
	}
	if b, ok := nv.Value.(bool); ok {
		if b {
			nv.Value = int64(1)
		} else {
			nv.Value = int64(0)
		}
		return nil
	}
	rv := reflect.ValueOf(nv.Value)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		nv.Value = rv.Int()
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		nv.Value = int64(rv.Uint())
		return nil
	case reflect.Float32, reflect.Float64:
		nv.Value = rv.Float()
		return nil
	case reflect.Bool:
		if rv.Bool() {
			nv.Value = int64(1)
		} else {
			nv.Value = int64(0)
		}
		return nil
	case reflect.String:
		nv.Value = rv.String()
		return nil
	}
	return driver.ErrSkip
}

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cs := cstr(query)
	var st uintptr
	var tail *byte
	rc := fnPrepareV2(c.db, &cs[0], int32(len(query)), &st, &tail)
	runtime.KeepAlive(cs)
	if rc != sqliteOK {
		return nil, dbError(c.db, rc)
	}
	return &stmt{c: c, st: st}, nil
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		if err := c.execRaw(query); err != nil {
			return nil, err
		}
		return execResult{lastID: fnLastInsertRowid(c.db), affected: fnChanges64(c.db)}, nil
	}
	s, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.(*stmt).ExecContext(ctx, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	st := s.(*stmt)
	r, err := st.query(ctx, args, true)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return r, nil
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mode := "BEGIN IMMEDIATE"
	if opts.ReadOnly || c.readOnly {
		mode = "BEGIN"
	}
	if err := c.execRaw(mode); err != nil {
		return nil, err
	}
	return &tx{c: c}, nil
}

func (c *conn) Close() error {
	if c.db == 0 {
		return nil
	}
	rc := fnCloseV2(c.db)
	c.db = 0
	if rc != sqliteOK {
		return fmt.Errorf("sqlite close (%d)", rc)
	}
	return nil
}

type tx struct{ c *conn }

func (t *tx) Commit() error   { return t.c.execRaw("COMMIT") }
func (t *tx) Rollback() error { return t.c.execRaw("ROLLBACK") }

type stmt struct {
	c  *conn
	st uintptr
}

func (s *stmt) NumInput() int { return -1 }

func (s *stmt) Close() error {
	if s.st == 0 {
		return nil
	}
	rc := fnFinalize(s.st)
	s.st = 0
	if rc != sqliteOK {
		return dbError(s.c.db, rc)
	}
	return nil
}

func (s *stmt) bind(args []driver.NamedValue) error {
	fnReset(s.st)
	fnClearBindings(s.st)
	for i, nv := range args {
		idx := int32(nv.Ordinal)
		if idx <= 0 {
			idx = int32(i + 1)
		}
		var rc int32
		switch v := nv.Value.(type) {
		case nil:
			rc = fnBindNull(s.st, idx)
		case int64:
			rc = fnBindInt64(s.st, idx, v)
		case bool:
			if v {
				rc = fnBindInt64(s.st, idx, 1)
			} else {
				rc = fnBindInt64(s.st, idx, 0)
			}
		case float64:
			rc = fnBindDouble(s.st, idx, v)
		case string:
			if len(v) == 0 {
				var z byte
				rc = fnBindText(s.st, idx, &z, 0, sqliteTransient)
			} else {
				b := []byte(v)
				rc = fnBindText(s.st, idx, &b[0], int32(len(b)), sqliteTransient)
				runtime.KeepAlive(b)
			}
		case []byte:
			if v == nil {
				rc = fnBindNull(s.st, idx)
			} else if len(v) == 0 {
				rc = fnBindZeroBlob(s.st, idx, 0)
			} else {
				rc = fnBindBlob(s.st, idx, &v[0], int32(len(v)), sqliteTransient)
				runtime.KeepAlive(v)
			}
		default:
			return fmt.Errorf("sqlite: unsupported bind type %T", v)
		}
		if rc != sqliteOK {
			return dbError(s.c.db, rc)
		}
	}
	return nil
}

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return nil, errors.New("use ExecContext")
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.st == 0 {
		return execResult{}, nil
	}
	if err := s.bind(args); err != nil {
		return nil, err
	}
	rc := fnStep(s.st)
	fnReset(s.st)
	if rc != sqliteDone && rc != sqliteRow {
		return nil, dbError(s.c.db, rc)
	}
	return execResult{lastID: fnLastInsertRowid(s.c.db), affected: fnChanges64(s.c.db)}, nil
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return nil, errors.New("use QueryContext")
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.query(ctx, args, false)
}

func (s *stmt) query(ctx context.Context, args []driver.NamedValue, ownStmt bool) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.st == 0 {
		return &rows{cols: nil, done: true}, nil
	}
	if err := s.bind(args); err != nil {
		return nil, err
	}
	n := int(fnColumnCount(s.st))
	cols := make([]string, n)
	for i := 0; i < n; i++ {
		cols[i] = gostring(fnColumnName(s.st, int32(i)))
	}
	return &rows{s: s, cols: cols, ownStmt: ownStmt}, nil
}

type execResult struct {
	lastID   int64
	affected int64
}

func (r execResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r execResult) RowsAffected() (int64, error) { return r.affected, nil }

type rows struct {
	s       *stmt
	cols    []string
	ownStmt bool
	done    bool
}

func (r *rows) Columns() []string { return r.cols }

func (r *rows) Next(dest []driver.Value) error {
	if r.done || r.s == nil || r.s.st == 0 {
		return io.EOF
	}
	rc := fnStep(r.s.st)
	if rc == sqliteDone {
		r.done = true
		return io.EOF
	}
	if rc != sqliteRow {
		r.done = true
		return dbError(r.s.c.db, rc)
	}
	for i := range dest {
		col := int32(i)
		switch fnColumnType(r.s.st, col) {
		case sqliteNull:
			dest[i] = nil
		case sqliteInteger:
			dest[i] = fnColumnInt64(r.s.st, col)
		case sqliteFloat:
			dest[i] = fnColumnDouble(r.s.st, col)
		case sqliteText:
			n := int(fnColumnBytes(r.s.st, col))
			if n == 0 {
				dest[i] = ""
			} else {
				p := fnColumnText(r.s.st, col)
				dest[i] = string(unsafe.Slice(p, n))
			}
		case sqliteBlob:
			n := int(fnColumnBytes(r.s.st, col))
			if n == 0 {
				dest[i] = []byte{}
			} else {
				p := fnColumnBlob(r.s.st, col)
				buf := make([]byte, n)
				copy(buf, unsafe.Slice(p, n))
				dest[i] = buf
			}
		}
	}
	return nil
}

func (r *rows) Close() error {
	r.done = true
	if r.s == nil {
		return nil
	}
	if r.ownStmt {
		return r.s.Close()
	}
	if r.s.st != 0 {
		fnReset(r.s.st)
	}
	return nil
}
