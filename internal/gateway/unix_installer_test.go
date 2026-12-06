package gateway

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUnixInstallerSignedRollback(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix installer")
	}
	for _, name := range []string{"sh", "openssl", "curl", "tar"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " unavailable")
		}
	}
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		t.Skip("unsupported fixture architecture")
	}
	asset := "magterm-agent-" + runtime.GOOS + "-" + arch + ".tar.gz"
	var packed bytes.Buffer
	gz := gzip.NewWriter(&packed)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo 1.2.29; exit 0; fi\nif [ \"$1\" = uninstall ]; then exit 0; fi\n[ ! -e \"$HOME/.local/bin/magterm\" ] || exit 1\nmkdir -p \"$HOME/.magterm\"\nprintf '%s' new > \"$HOME/.magterm/joined_relay.json\"\n[ \"${FAIL_JOIN:-0}\" != 1 ]\n")
	if err := tw.WriteHeader(&tar.Header{Name: strings.TrimSuffix(asset, ".tar.gz") + "/magterm-agent", Mode: 0755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(packed.Bytes())
	manifest := []byte(fmt.Sprintf("# magterm release v1.2.29\n%x  %s\n", sum, asset))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(manifest)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	badSig := append([]byte(nil), sig...)
	badSig[0] ^= 0xff
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "SHA256SUMS.txt":
			w.Write(manifest)
		case "SHA256SUMS.sig":
			if strings.HasPrefix(r.URL.Path, "/bad/") {
				w.Write(badSig)
			} else {
				w.Write(sig)
			}
		case asset:
			w.Write(packed.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	script := func(base string) string {
		return strings.NewReplacer("@VERSION@", "1.2.29", "@RELEASE@", "1.2.29", "@BIN@", "magterm-agent", "@BUNDLE@", "test", "@KEY@", string(pub), "@DOWNLOAD@", "get_release '"+base+"'").Replace(unixInstallTemplate)
	}
	for _, tc := range []struct {
		name                            string
		existing, fail, invalid, legacy bool
	}{
		{name: "fresh"}, {name: "rollback", existing: true, fail: true}, {name: "bad signature", existing: true, invalid: true}, {name: "protect legacy", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "测试 User")
			dir := filepath.Join(home, ".local", "bin")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "magterm-agent")
			state := filepath.Join(home, ".magterm", "joined_relay.json")
			old := []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo 1.2.28; else exit 0; fi\n")
			if tc.existing {
				if err := os.WriteFile(target, old, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(state), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(state, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.legacy {
				if err := os.WriteFile(filepath.Join(dir, "magterm"), old, 0755); err != nil {
					t.Fatal(err)
				}
			}
			base := srv.URL
			if tc.invalid {
				base += "/bad"
			}
			cmd := exec.Command("sh", "-c", script(base))
			cmd.Env = append(os.Environ(), "HOME="+home, "MAGTERM_HOME="+filepath.Dir(state))
			if tc.fail {
				cmd.Env = append(cmd.Env, "FAIL_JOIN=1")
			}
			out, err := cmd.CombinedOutput()
			wantFail := tc.fail || tc.invalid || tc.legacy
			if (err != nil) != wantFail {
				t.Fatalf("err=%v output=%s", err, out)
			}
			got, readErr := os.ReadFile(target)
			if tc.existing && wantFail {
				if readErr != nil || !bytes.Equal(got, old) {
					t.Fatalf("old binary lost: %v", readErr)
				}
				b, e := os.ReadFile(state)
				if e != nil || string(b) != "old" {
					t.Fatalf("old state lost: %q %v", b, e)
				}
			} else if !wantFail {
				if readErr != nil || !bytes.Equal(got, body) {
					t.Fatalf("new binary missing: %v", readErr)
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatalf("unexpected install: %v", readErr)
			}
		})
	}
}

func TestUnixInstallerEmbeddedShellSyntax(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
	for _, role := range []string{"terminal", "gateway"} {
		install := buildInstallAndJoinCmdWithRole("test", "https://relay.example.test", role)
		if out, err := exec.Command("sh", "-n", "-c", "if false; then :; else "+install+"; fi").CombinedOutput(); err != nil {
			t.Fatalf("%s embedded installer: %v %s", role, err, out)
		}
	}
}
