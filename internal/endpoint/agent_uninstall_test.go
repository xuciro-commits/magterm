package endpoint

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCleanRuntimeResidueZeroResidueVsControllerDB(t *testing.T) {
	// 1. Pure endpoint directory (no magterm.db) -> zero residue left behind!
	pureBase := t.TempDir()
	pureHome := filepath.Join(pureBase, ".magterm")
	if err := os.MkdirAll(filepath.Join(pureHome, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"service.log",
		filepath.Join("run", "daemon.lock"),
		filepath.Join("run", "daemon.info"),
		filepath.Join("run", "windows-task.owned"),
	} {
		if err := os.WriteFile(filepath.Join(pureHome, rel), []byte("runtime"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	CleanRuntimeResidue(pureHome)

	if _, err := os.Stat(pureHome); !os.IsNotExist(err) {
		entries, _ := os.ReadDir(pureHome)
		t.Fatalf("expected pure endpoint home removed with zero residue, stat err=%v entries=%v", err, entries)
	}

	// 2. Controller directory containing magterm.db -> preserves all controller data and runtime files.
	ctrlBase := t.TempDir()
	ctrlHome := filepath.Join(ctrlBase, ".magterm")
	if err := os.MkdirAll(filepath.Join(ctrlHome, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctrlHome, "magterm.db"), []byte("sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctrlHome, "service.log"), []byte("controller log"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctrlHome, "run", "daemon.info"), []byte("123 agent"), 0600); err != nil {
		t.Fatal(err)
	}

	CleanRuntimeResidue(ctrlHome)

	if _, err := os.Stat(filepath.Join(ctrlHome, "run", "daemon.info")); err != nil {
		t.Fatalf("controller runtime info must be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ctrlHome, "magterm.db")); err != nil {
		t.Fatalf("controller magterm.db must be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ctrlHome, "service.log")); err != nil {
		t.Fatalf("controller service.log must be preserved: %v", err)
	}
}

func TestCleanRuntimeResiduePreservesUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"service.log", "run/daemon.info", "run/other.txt", "personal.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	CleanRuntimeResidue(dir)
	for _, name := range []string{"run/other.txt", "personal.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(name, err)
		}
	}
	for _, name := range []string{"service.log", "run/daemon.info"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
}
