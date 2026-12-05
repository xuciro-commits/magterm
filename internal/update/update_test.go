package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNewerSemver(t *testing.T) {
	cases := []struct {
		cand, cur string
		want      bool
	}{
		{"v0.8.6", "0.8.5", true},
		{"0.9.0", "0.8.9", true},
		{"1.0.0", "0.9.9", true},
		{"0.8.5", "0.8.5", false},
		{"0.8.4", "0.8.5", false},
		{"0.8.5", "0.8.5-rc.1", true},
		{"0.8.5-rc.1", "0.8.5", false},
		{"0.8.5-rc.2", "0.8.5-rc.1", true},
		{"invalid", "0.8.5", false},
	}
	for _, tc := range cases {
		if got := Newer(tc.cand, tc.cur); got != tc.want {
			t.Fatalf("Newer(%q, %q) = %v, want %v", tc.cand, tc.cur, got, tc.want)
		}
	}
}

func TestCheckLatestETagAndFallback(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v0.8.6"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.URL.Path == "/repos/rate/limit/releases/latest" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"v0.8.6"`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.8.6",
			"name":     "Magterm v0.8.6",
			"body":     "在线不停机升级",
			"html_url": "https://example.test/releases/tag/v0.8.6",
			"assets": []map[string]any{
				{"name": "Magterm-macos-arm64.zip", "browser_download_url": "https://example.test/app.zip", "size": 1234},
			},
		})
	}))
	defer api.Close()

	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/rate/limit/releases/tag/v0.8.7", http.StatusFound)
	}))
	defer web.Close()

	cfg := Config{Repo: "xuciro-commits/magterm", APIBase: api.URL, WebBase: web.URL, CurrentVersion: "0.8.5"}
	rel, etag, notMod, err := CheckLatest(context.Background(), cfg, "")
	if err != nil || notMod || rel == nil || rel.Version != "0.8.6" || etag != `"v0.8.6"` {
		t.Fatalf("unexpected first check: rel=%+v etag=%q notMod=%v err=%v", rel, etag, notMod, err)
	}
	rel2, _, notMod2, err := CheckLatest(context.Background(), cfg, etag)
	if err != nil || !notMod2 || rel2 != nil {
		t.Fatalf("expected 304 not modified: rel=%+v notMod=%v err=%v", rel2, notMod2, err)
	}

	cfgFallback := Config{Repo: "rate/limit", APIBase: api.URL, WebBase: web.URL, CurrentVersion: "0.8.5"}
	rel3, _, _, err := CheckLatest(context.Background(), cfgFallback, "")
	if err != nil || rel3 == nil || rel3.Version != "0.8.7" {
		t.Fatalf("fallback failed: rel=%+v err=%v", rel3, err)
	}
}

func makeFakeAppZip(t *testing.T, ver string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "Magterm.app/Contents/MacOS/magterm", Method: zip.Deflate}
	hdr.SetMode(0755)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("#!/bin/sh\necho " + ver + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDownloadVerifyAndSwapRollback(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("macOS arm64 bundle test")
	}
	zipBytes := makeFakeAppZip(t, "0.8.6")
	sum := sha256.Sum256(zipBytes)
	goodSum := hex.EncodeToString(sum[:])
	badSum := "0000000000000000000000000000000000000000000000000000000000000000"
	currentSum := goodSum

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Magterm-macos-arm64.zip":
			_, _ = w.Write(zipBytes)
		case "/SHA256SUMS.txt":
			_, _ = w.Write([]byte(currentSum + "  Magterm-macos-arm64.zip\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	rel := &Release{
		Tag:     "v0.8.6",
		Version: "0.8.6",
		Assets: []Asset{
			{Name: "Magterm-macos-arm64.zip", URL: srv.URL + "/Magterm-macos-arm64.zip", Size: int64(len(zipBytes))},
			{Name: "SHA256SUMS.txt", URL: srv.URL + "/SHA256SUMS.txt"},
		},
	}

	workDir := t.TempDir()
	cfg := Config{CurrentVersion: "0.8.5", WorkDir: workDir}

	noSums := *rel
	noSums.Assets = noSums.Assets[:1]
	if _, err := DownloadAndVerify(context.Background(), cfg, &noSums, true, nil); err == nil {
		t.Fatal("missing checksum accepted")
	}
	currentSum = badSum
	if _, err := DownloadAndVerify(context.Background(), cfg, rel, true, nil); err == nil {
		t.Fatal("expected checksum mismatch error")
	}

	currentSum = goodSum
	staged, err := DownloadAndVerify(context.Background(), cfg, rel, true, nil)
	if err != nil {
		t.Fatalf("DownloadAndVerify failed: %v", err)
	}

	currentSum = badSum
	if _, e := DownloadAndVerify(context.Background(), cfg, rel, true, nil); e == nil {
		t.Fatal("bad retry accepted")
	}
	if _, e := os.Stat(staged); e != nil {
		t.Fatal("failed retry erased verified candidate", e)
	}
	dirs, e := os.ReadDir(filepath.Join(workDir, "updates", rel.Version))
	if e != nil || len(dirs) != 1 {
		t.Fatalf("failed attempt leaked: %v %v", dirs, e)
	}

	appDir := filepath.Join(t.TempDir(), "Magterm.app")
	if err := os.MkdirAll(filepath.Join(appDir, "Contents", "MacOS"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Contents", "MacOS", "magterm"), []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	bak, err := SwapAtomic(staged, appDir)
	if err != nil {
		t.Fatalf("SwapAtomic failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(appDir, "Contents", "MacOS", "magterm"))
	if err != nil || !bytes.Contains(raw, []byte("0.8.6")) {
		t.Fatalf("expected new app binary, got %q err=%v", string(raw), err)
	}
	if err := Rollback(bak, appDir); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}
	rawOld, err := os.ReadFile(filepath.Join(appDir, "Contents", "MacOS", "magterm"))
	if err != nil || string(rawOld) != "old" {
		t.Fatalf("expected restored old binary, got %q err=%v", string(rawOld), err)
	}
}

func TestAdHocSignatureClassification(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"Identifier=dev.magterm.app\nSignature=adhoc\nTeamIdentifier=not set\n", true},
		{"Signature size=2345\nTeamIdentifier=not set\n", false},
		{"Authority=Magterm Community Code Signing\nTeamIdentifier=not set\n", false},
		{"Authority=Apple Development\nTeamIdentifier=ABCDE\n", false},
		{"", false},
	} {
		if got := isAdHocSignature(tc.raw); got != tc.want {
			t.Errorf("classification %q: got %v want %v", tc.raw, got, tc.want)
		}
	}
}

func TestSelectAssetWindows(t *testing.T) {
	rel := &Release{
		Tag:     "v1.2.8",
		Version: "1.2.8",
		Assets: []Asset{
			{Name: "Magterm-macos-arm64.zip", URL: "https://example.invalid/mac.zip"},
			{Name: "magterm-windows-amd64.zip", URL: "https://example.invalid/win-amd64.zip"},
			{Name: "magterm-windows-arm64.zip", URL: "https://example.invalid/win-arm64.zip"},
		},
	}
	a, ok := SelectAsset(rel, "windows", "amd64", false)
	if !ok || a.Name != "magterm-windows-amd64.zip" {
		t.Fatalf("expected magterm-windows-amd64.zip, got %+v ok=%v", a, ok)
	}
	a2, ok2 := SelectAsset(rel, "windows", "arm64", false)
	if !ok2 || a2.Name != "magterm-windows-arm64.zip" {
		t.Fatalf("expected magterm-windows-arm64.zip, got %+v ok=%v", a2, ok2)
	}
}

func TestCheckLatestFreshRevalidatesAPIAndFallback(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" || r.Header.Get("Cache-Control") != "no-cache, max-age=0" || r.Header.Get("Pragma") != "no-cache" {
			t.Error("fresh request reused a conditional cache")
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer api.Close()
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cache-Control") != "no-cache, max-age=0" {
			t.Error("fallback failed to revalidate")
		}
		http.Redirect(w, r, "/xuciro-commits/magterm/releases/tag/v1.2.23", http.StatusFound)
	}))
	defer web.Close()
	rel, etag, notMod, err := CheckLatestFresh(context.Background(), Config{APIBase: api.URL, WebBase: web.URL, CurrentVersion: "1.2.22"})
	if err != nil || rel == nil || rel.Version != "1.2.23" || etag != "" || notMod {
		t.Fatal(rel, etag, notMod, err)
	}
}
