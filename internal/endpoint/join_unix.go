//go:build darwin || linux

package endpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func managedAgentPID(dir string) int {
	if !IsDaemonLockHeld(dir) {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(dir, "run", "daemon.info"))
	if err != nil {
		return 0
	}
	f := strings.Fields(string(raw))
	if len(f) != 2 || f[1] != "agent" {
		return 0
	}
	pid, _ := strconv.Atoi(f[0])
	return pid
}

func waitManagedAgent(ctx context.Context, dir, node string, previous int) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if pid := managedAgentPID(dir); pid > 0 && pid != previous {
			ready, err := os.ReadFile(filepath.Join(dir, "run", "relay.ready"))
			if err == nil && strings.TrimSpace(string(ready)) == fmt.Sprintf("%d %s", pid, node) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("受控端未收到真实中继注册回执: %w；请检查 service.log", ctx.Err())
		case <-tick.C:
		}
	}
}

// JoinUnixAutostart treats pairing, legacy service migration, startup and
// relay registration as one operation. The installer separately restores
// the previous executable if this operation fails.
func JoinUnixAutostart(exe, dir, raw string) (jb JoinBundle, retErr error) {
	jb, _, _, err := DecodeBundle(raw)
	if err != nil {
		return jb, err
	}
	exe, err = endpointExecutable(exe)
	if err != nil {
		return jb, err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return jb, err
	}
	state := StatePath(dir)
	var previous []byte
	st, err := os.Lstat(state)
	if err == nil {
		if !st.Mode().IsRegular() {
			return jb, errors.New("旧绑定不是普通文件")
		}
		previous, err = os.ReadFile(state)
		if err != nil {
			return jb, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return jb, err
	}
	hadState := st != nil
	migration, err := PrepareUnixLegacyMigration(exe, dir)
	if err != nil {
		return jb, err
	}
	existingService, attempted, saved := false, false, false
	defer func() {
		if retErr == nil {
			return
		}
		var rollback []error
		if attempted && (!existingService || migration != nil) {
			rollback = append(rollback, UnregisterAutostart(dir))
		}
		if saved && (migration == nil || migration.archive == "") {
			if hadState {
				rollback = append(rollback, os.WriteFile(state, previous, 0600))
			} else {
				rollback = append(rollback, RemoveBundle(dir))
			}
		}
		if migration != nil {
			rollback = append(rollback, migration.Rollback())
		}
		retErr = errors.Join(append([]error{retErr}, rollback...)...)
	}()
	if !CanCleanEndpointHome(dir) {
		return jb, errors.New("不是独立受控端目录；旧控制端数据归属无法确认")
	}
	path, expected, err := endpointServiceConfig(runtime.GOOS, exe, dir)
	if err != nil {
		return jb, err
	}
	_, existingService, err = ownedEndpointConfig(runtime.GOOS, path, expected, exe, dir)
	if err != nil {
		return jb, err
	}
	previousPID := managedAgentPID(dir)
	saved = true
	jb, err = SaveBundle(dir, raw)
	if err != nil {
		return jb, err
	}
	attempted = true
	if err = RegisterAutostart(exe, dir); err != nil {
		return jb, fmt.Errorf("自启动注册失败（尚未完成安装）: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err = waitManagedAgent(ctx, dir, jb.NodeID, previousPID); err != nil {
		return jb, err
	}
	if migration != nil {
		if err = migration.Commit(); err != nil {
			return jb, err
		}
	}
	return jb, nil
}
