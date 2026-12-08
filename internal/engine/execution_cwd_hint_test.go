package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveMissingCwdIncludesWorkspaceRecoveryHint(t *testing.T) {
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("eval root: %v", err)
	}
	w := Workspace{Name: "home", Root: realRoot}
	missing := filepath.Join(realRoot, ".build", "wt-removed")
	_, err = resolve(Admin, w, Spec{Command: "pwd", Cwd: missing})
	if err == nil {
		t.Fatal("expected error for missing cwd")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if ErrorEffect(err) != EffectNone {
		t.Fatalf("expected EffectNone, got %v", ErrorEffect(err))
	}
	msg := err.Error()
	if !strings.Contains(msg, "allowed_root=") || !strings.Contains(msg, "default_cwd=") || !strings.Contains(msg, realRoot) {
		t.Fatalf("expected workspace recovery paths in error, got %q", msg)
	}
}
