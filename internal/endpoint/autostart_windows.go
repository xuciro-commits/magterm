//go:build windows

package endpoint

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows/registry"
)

const endpointRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const endpointRunValue = "Magterm"

func readWindowsRun(key registry.Key, name string) (string, bool, error) {
	value, typ, err := key.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if typ != registry.SZ {
		return "", false, fmt.Errorf("unexpected Run value type %d", typ)
	}
	return value, true, nil
}

// Use the Unicode registry API: reg.exe stdout depends on the active code page.
func ensureWindowsRun(key registry.Key, name, exe string) error {
	value, exists, err := readWindowsRun(key, name)
	if err != nil {
		return err
	}
	if exists && !ownsWindowsRegistry(value, exe) {
		return errors.New("已有其他 Magterm 自启动；拒绝覆盖")
	}
	if !exists {
		if err := key.SetStringValue(name, windowsRunCommand(exe)); err != nil {
			return err
		}
	}
	value, exists, err = readWindowsRun(key, name)
	if err != nil || !exists || !ownsWindowsRegistry(value, exe) {
		return fmt.Errorf("Windows 注册表自启动创建后验证失败: exists=%t err=%v", exists, err)
	}
	return nil
}

func deleteOwnedWindowsRun(key registry.Key, name, exe string) error {
	value, exists, err := readWindowsRun(key, name)
	if err != nil || !exists || !ownsWindowsRegistry(value, exe) {
		return err
	}
	return key.DeleteValue(name)
}

// Task Scheduler's Unicode XML API avoids schtasks /Query writing legacy
// console-code-page bytes despite declaring UTF-16 in the XML header.
// Base64 keeps the native task response independent of shell output encoding.
func queryWindowsTask(ctx context.Context, name string) ([]byte, bool, error) {
	quoted := "'" + strings.ReplaceAll(name, "'", "''") + "'"
	script := `$ErrorActionPreference='Stop'; [Console]::OutputEncoding=[Text.UTF8Encoding]::new($false); $n=` + quoted + `; $t=@(Get-ScheduledTask -TaskPath '\' | Where-Object {$_.TaskName -ieq $n}); if($t.Count -eq 0){exit 0}; if($t.Count -ne 1){throw 'Ambiguous scheduled task'}; $xml=Export-ScheduledTask -TaskPath '\' -TaskName $n; [Console]::Write([Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($xml)))`
	var cmd []byte
	for _, v := range utf16.Encode([]rune(script)) {
		cmd = append(cmd, byte(v), byte(v>>8))
	}
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(cmd)).Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			return nil, false, fmt.Errorf("读取计划任务: %w: %s", err, windowsText(e.Stderr))
		}
		return nil, false, err
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil, false, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, false, fmt.Errorf("计划任务 XML 解码失败: %w", err)
	}
	return append([]byte{0xff, 0xfe}, raw...), true, nil
}

func createReliableWindowsTask(ctx context.Context, exe, dir, name string, replace bool) error {
	u, err := user.Current()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(u.Uid, "S-1-") {
		return errors.New("无法识别 Windows 用户 SID")
	}
	if err = os.MkdirAll(filepath.Join(dir, "run"), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Join(dir, "run"), "task-*.xml")
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	_, err = f.Write(windowsTaskBytes(reliableWindowsTaskXML(exe, u.Uid)))
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	args := []string{"/Create", "/TN", name, "/XML", path}
	if replace {
		args = append(args, "/F")
	}
	out, err := exec.CommandContext(ctx, "schtasks.exe", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks /Create: %w: %s", err, strings.TrimSpace(windowsText(out)))
	}
	return nil
}

func registerWindowsEndpoint(ctx context.Context, exe, dir string) error {
	if !windowsDefaultEndpointDir(dir) {
		return errors.New("Windows 自启动仅支持默认受控端目录")
	}
	task, taskExists, err := queryWindowsTask(ctx, "Magterm")
	if err != nil {
		return err
	}
	if taskExists && !ownsWindowsTask(task, exe) {
		return errors.New("已有其他 Magterm 自启动任务；拒绝覆盖")
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, endpointRunKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("读取 Windows Run: %w", err)
	}
	defer key.Close()
	value, exists, err := readWindowsRun(key, endpointRunValue)
	if err != nil {
		return fmt.Errorf("读取 Windows Run: %w", err)
	}
	if exists && !ownsWindowsRegistry(value, exe) {
		return errors.New("已有其他 Magterm 自启动；拒绝覆盖")
	}
	backend := "task"
	taskErr := createReliableWindowsTask(ctx, exe, dir, "Magterm", taskExists)
	if taskErr == nil {
		out, found, err := queryWindowsTask(ctx, "Magterm")
		if err != nil || !found || !ownsWindowsTask(out, exe) {
			return fmt.Errorf("Windows 自启动任务创建后验证失败: %v", err)
		}
		if err := deleteOwnedWindowsRun(key, endpointRunValue, exe); err != nil {
			return err
		}
	} else {
		if taskExists {
			return taskErr
		}
		backend = "registry"
		if err := ensureWindowsRun(key, endpointRunValue, exe); err != nil {
			return fmt.Errorf("计划任务: %v；注册表: %w", taskErr, err)
		}
		fmt.Fprintln(os.Stderr, "计划任务不可用，已验证注册表自启动:", taskErr)
	}
	marker := filepath.Join(dir, "run", "windows-task.owned")
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(exe+"\nagent\n"+backend+"\n"), 0600)
}

func unregisterWindowsEndpoint(ctx context.Context, exe, dir string) error {
	if !windowsDefaultEndpointDir(dir) {
		return nil
	}
	b, found, err := queryWindowsTask(ctx, "Magterm")
	if err != nil {
		return err
	}
	if found && ownsWindowsTask(b, exe) {
		if out, err := exec.CommandContext(ctx, "schtasks.exe", "/Delete", "/F", "/TN", "Magterm").CombinedOutput(); err != nil {
			return fmt.Errorf("删除计划任务: %w: %s", err, windowsText(out))
		}
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, endpointRunKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	if err == nil {
		defer key.Close()
		if err := deleteOwnedWindowsRun(key, endpointRunValue, exe); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(dir, "run", "windows-task.owned"))
	return nil
}
