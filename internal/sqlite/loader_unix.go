//go:build !windows

package sqlite

import (
	"fmt"
	"os"
	"runtime"

	"github.com/ebitengine/purego"
)

func candidates() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/usr/lib/libsqlite3.dylib", "libsqlite3.dylib"}
	}
	out := []string{
		"libsqlite3.so.0",
		"libsqlite3.so",
		"/lib/x86_64-linux-gnu/libsqlite3.so.0",
		"/lib/aarch64-linux-gnu/libsqlite3.so.0",
		"/usr/lib/libsqlite3.so.0",
	}
	if prefix := os.Getenv("PREFIX"); prefix != "" {
		out = append([]string{prefix + "/lib/libsqlite3.so"}, out...)
	}
	return out
}

func loadSQLiteSymbols() error {
	var lib uintptr
	var lastErr error
	for _, name := range candidates() {
		h, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err == nil {
			lib = h
			break
		}
		lastErr = err
	}
	if lib == 0 {
		return fmt.Errorf("sqlite: failed to dlopen system libsqlite3: %w", lastErr)
	}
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
	if sym, err := purego.Dlsym(lib, "sqlite3_changes64"); err == nil && sym != 0 {
		purego.RegisterFunc(&fnChanges64, sym)
	} else {
		var fnChanges32 func(db uintptr) int32
		purego.RegisterLibFunc(&fnChanges32, lib, "sqlite3_changes")
		fnChanges64 = func(db uintptr) int64 { return int64(fnChanges32(db)) }
	}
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
	return nil
}
