//go:build windows

package sqlite

import (
	"fmt"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

func loadSQLiteSymbols() error {
	// winsqlite3.dll ships natively in System32 on Windows 10 (1607+) and Windows 11.
	dlls := []*windows.LazyDLL{
		windows.NewLazySystemDLL("winsqlite3.dll"),
		windows.NewLazyDLL("sqlite3.dll"),
	}
	var chosen *windows.LazyDLL
	var lastErr error
	for _, d := range dlls {
		if err := d.Load(); err == nil {
			chosen = d
			break
		} else {
			lastErr = err
		}
	}
	if chosen == nil {
		return fmt.Errorf("sqlite: failed to load winsqlite3.dll or sqlite3.dll: %w", lastErr)
	}

	bind := func(fnPtr any, name string) error {
		proc := chosen.NewProc(name)
		if err := proc.Find(); err != nil {
			return fmt.Errorf("sqlite: missing symbol %s in %s: %w", name, chosen.Name, err)
		}
		purego.RegisterFunc(fnPtr, proc.Addr())
		return nil
	}

	req := []struct {
		ptr  any
		name string
	}{
		{&fnOpenV2, "sqlite3_open_v2"},
		{&fnCloseV2, "sqlite3_close_v2"},
		{&fnBusyTimeout, "sqlite3_busy_timeout"},
		{&fnExec, "sqlite3_exec"},
		{&fnFree, "sqlite3_free"},
		{&fnErrmsg, "sqlite3_errmsg"},
		{&fnErrstr, "sqlite3_errstr"},
		{&fnPrepareV2, "sqlite3_prepare_v2"},
		{&fnFinalize, "sqlite3_finalize"},
		{&fnReset, "sqlite3_reset"},
		{&fnClearBindings, "sqlite3_clear_bindings"},
		{&fnStep, "sqlite3_step"},
		{&fnLastInsertRowid, "sqlite3_last_insert_rowid"},
		{&fnBindNull, "sqlite3_bind_null"},
		{&fnBindInt64, "sqlite3_bind_int64"},
		{&fnBindDouble, "sqlite3_bind_double"},
		{&fnBindText, "sqlite3_bind_text"},
		{&fnBindBlob, "sqlite3_bind_blob"},
		{&fnBindZeroBlob, "sqlite3_bind_zeroblob"},
		{&fnColumnCount, "sqlite3_column_count"},
		{&fnColumnName, "sqlite3_column_name"},
		{&fnColumnType, "sqlite3_column_type"},
		{&fnColumnInt64, "sqlite3_column_int64"},
		{&fnColumnDouble, "sqlite3_column_double"},
		{&fnColumnBlob, "sqlite3_column_blob"},
		{&fnColumnText, "sqlite3_column_text"},
		{&fnColumnBytes, "sqlite3_column_bytes"},
	}
	for _, item := range req {
		if err := bind(item.ptr, item.name); err != nil {
			return err
		}
	}

	if p64 := chosen.NewProc("sqlite3_changes64"); p64.Find() == nil {
		purego.RegisterFunc(&fnChanges64, p64.Addr())
	} else {
		var fnChanges32 func(db uintptr) int32
		if err := bind(&fnChanges32, "sqlite3_changes"); err != nil {
			return err
		}
		fnChanges64 = func(db uintptr) int64 { return int64(fnChanges32(db)) }
	}
	return nil
}
