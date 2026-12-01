package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/update"
	"magterm/scripts/signing"
)

// Only exact, signed release assets are accepted, regardless of transport.
// Keep a private cache scoped to the running version and architecture.
type relayArtifact struct {
	archive, sums, sig []byte
}

const relayArtifactLimit = 32 << 20

func (a relayArtifact) verify(version, name string) error {
	if len(a.archive) == 0 || len(a.archive) > relayArtifactLimit || len(a.sums) > 256<<10 || len(a.sig) > 4096 {
		return errors.New("发行制品大小无效")
	}
	if e := signing.Verify(a.sums, a.sig, version); e != nil {
		return fmt.Errorf("发行签名校验失败: %w", e)
	}
	expected := update.ParseSHA256Sums(bytes.NewReader(a.sums))[name]
	got := sha256.Sum256(a.archive)
	if expected == "" || !strings.EqualFold(expected, hex.EncodeToString(got[:])) {
		return errors.New("发行制品 SHA256 校验失败")
	}
	return nil
}

func readRelayAsset(path string, limit int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errors.New("缓存制品大小无效")
	}
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil {
		return nil, e
	}
	if int64(len(b)) > limit {
		return nil, errors.New("缓存制品大小无效")
	}
	return b, nil
}

func readRelayArtifact(dir, name string) (relayArtifact, error) {
	var a relayArtifact
	var e error
	if a.archive, e = readRelayAsset(filepath.Join(dir, name), relayArtifactLimit); e != nil {
		return a, e
	}
	if a.sums, e = readRelayAsset(filepath.Join(dir, "SHA256SUMS.txt"), 256<<10); e != nil {
		return a, e
	}
	a.sig, e = readRelayAsset(filepath.Join(dir, "SHA256SUMS.sig"), 4096)
	return a, e
}

// Network errors may select the remote download path; verification errors may
// not. In either path the remote independently verifies the exact same release.
type relayDownloadError struct{ error }

func fetchRelayAsset(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("User-Agent", "magterm/"+engine.Version)
	resp, e := client.Do(req)
	if e != nil {
		return nil, relayDownloadError{e}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("发行服务明确拒绝或限流 (HTTP %d)，不自动改换下载入口", resp.StatusCode)
		}
		return nil, relayDownloadError{fmt.Errorf("HTTP %d", resp.StatusCode)}
	}
	if resp.ContentLength > limit {
		return nil, errors.New("发行制品大小超限")
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if e != nil {
		return nil, relayDownloadError{e}
	}
	if int64(len(b)) > limit {
		return nil, errors.New("发行制品大小超限")
	}
	return b, nil
}

func prepareRelayArtifact(ctx context.Context, dir, arch string, emit func(string)) (relayArtifact, error) {
	return prepareDeviceArtifact(ctx, dir, "linux", arch, emit)
}

func prepareDeviceArtifact(ctx context.Context, dir, osName, arch string, emit func(string)) (relayArtifact, error) {
	if (arch != "amd64" && arch != "arm64") || (osName != "linux" && osName != "darwin") {
		return relayArtifact{}, errors.New("不支持的设备系统或架构")
	}
	name := "magterm-" + osName + "-" + arch + ".tar.gz"
	root := filepath.Join(dir, "relay-artifacts", engine.Version)
	cache := filepath.Join(root, arch)
	if osName != "linux" {
		cache = filepath.Join(root, osName, arch)
	}
	if a, e := readRelayArtifact(cache, name); e == nil && a.verify(engine.Version, name) == nil {
		emit("cache")
		return a, nil
	}
	emit("local_download")
	client := &http.Client{Timeout: 35 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 10 {
			return errors.New("发行下载重定向不安全")
		}
		return nil
	}}
	base := update.DefaultWebBase + "/" + update.DefaultRepo + "/releases/download/v" + engine.Version + "/"
	var a relayArtifact
	var e error
	// Fetch and authenticate manifest before downloading the archive.
	if a.sums, e = fetchRelayAsset(ctx, client, base+"SHA256SUMS.txt", 256<<10); e != nil {
		return a, e
	}
	if a.sig, e = fetchRelayAsset(ctx, client, base+"SHA256SUMS.sig", 4096); e != nil {
		return a, e
	}
	if e = signing.Verify(a.sums, a.sig, engine.Version); e != nil {
		return a, fmt.Errorf("发行签名校验失败: %w", e)
	}
	if a.archive, e = fetchRelayAsset(ctx, client, base+name, relayArtifactLimit); e != nil {
		return a, e
	}
	emit("local_verify")
	if e = a.verify(engine.Version, name); e != nil {
		return a, e
	}
	// Cache publication is best effort; only validated in-memory bytes are sent.
	// Atomic rename per file is safe because a full verification is required
	// on every cache hit; temporary files are atomically renamed.
	if os.MkdirAll(cache, 0700) == nil {
		for n, b := range map[string][]byte{name: a.archive, "SHA256SUMS.txt": a.sums, "SHA256SUMS.sig": a.sig} {
			if f, err := os.CreateTemp(cache, ".asset-"); err == nil {
				tmp := f.Name()
				_, err = f.Write(b)
				if err == nil {
					err = f.Sync()
				}
				ce := f.Close()
				if err == nil {
					err = ce
				}
				if err == nil {
					_ = os.Rename(tmp, filepath.Join(cache, n))
				}
				_ = os.Remove(tmp)
			}
		}
	}
	return a, nil
}

// Encode only verified bytes as shell-safe, bounded lines. The remote script
// receives files in a private temporary directory and verifies them again.
func (a relayArtifact) shellPayload() string {
	var b strings.Builder
	for _, v := range []struct {
		name string
		data []byte
	}{{"$asset", a.archive}, {"SHA256SUMS.txt", a.sums}, {"SHA256SUMS.sig", a.sig}} {
		fmt.Fprintf(&b, "base64 -d > \"$tmp/%s\" <<'MAGTERM_ASSET_EOF' || fail \"SSH 制品传输失败\"\n", v.name)
		encoded := base64.StdEncoding.EncodeToString(v.data)
		for len(encoded) > 76 {
			b.WriteString(encoded[:76])
			b.WriteByte('\n')
			encoded = encoded[76:]
		}
		b.WriteString(encoded)
		b.WriteString("\nMAGTERM_ASSET_EOF\n")
	}
	return b.String()
}
