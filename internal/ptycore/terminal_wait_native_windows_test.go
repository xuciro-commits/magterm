//go:build windows

package ptycore

import (
	"encoding/base64"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTerminalWaitNativeChild(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_WAIT_CHILD") != "1" {
		return
	}
	if err := RunTerminalWait([]string{base64.StdEncoding.EncodeToString([]byte("fixture prompt")), os.Getenv("MAGTERM_TEST_WAIT_SECONDS"), "fixture"}); err != nil {
		t.Fatal(err)
	}
}
func TestTerminalWaitNativeConPTY(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range []bool{true, false} {
		t.Run(strconv.FormatBool(answer), func(t *testing.T) {
			seconds := "2"
			want := "MAGTERM_INPUT_RESULT fixture timed_out -"
			if answer {
				seconds = "10"
				want = "MAGTERM_INPUT_RESULT fixture answered Mg=="
			}
			lp, err := StartLocalPTY(LaunchSpec{Cwd: t.TempDir(), Argv: []string{exe, "-test.run=^TestTerminalWaitNativeChild$"}, Env: MergeEnv(os.Environ(), map[string]string{"MAGTERM_TEST_WAIT_CHILD": "1", "MAGTERM_TEST_WAIT_SECONDS": seconds}), Cols: 120, Rows: 36})
			if err != nil {
				t.Fatal(err)
			}
			chunks := make(chan string, 64)
			done := make(chan struct{})
			go func() {
				defer close(chunks)
				var b [8192]byte
				for {
					n, e := lp.Read(b[:])
					if n > 0 {
						select {
						case chunks <- string(b[:n]):
						case <-done:
							return
						}
					}
					if e != nil {
						return
					}
				}
			}()
			defer func() { close(done); _ = lp.Signal("SIGKILL", false); _ = lp.Close() }()
			timer := time.NewTimer(18 * time.Second)
			defer timer.Stop()
			output := ""
			sent := false
			for {
				select {
				case chunk, ok := <-chunks:
					if !ok {
						t.Fatalf("console ended before result: %q", output)
					}
					output += chunk
					if answer && !sent && strings.Contains(output, "fixture prompt") {
						sent = true
						if _, e := lp.Write([]byte("2\r")); e != nil {
							t.Fatal(e)
						}
					}
					if strings.Contains(output, want) {
						return
					}
				case <-timer.C:
					t.Fatalf("native terminal wait failed: %q", output)
				}
			}
		})
	}
}
