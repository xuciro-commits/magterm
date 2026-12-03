package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"magterm/scripts/signing"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultRepo    = "xuciro-commits/magterm"
	DefaultAPIBase = "https://api.github.com"
	DefaultWebBase = "https://github.com"
)

type Asset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
}

type Release struct {
	Tag         string  `json:"tag"`
	Version     string  `json:"version"`
	Name        string  `json:"name,omitempty"`
	Notes       string  `json:"notes,omitempty"`
	URL         string  `json:"url,omitempty"`
	PublishedAt string  `json:"published_at,omitempty"`
	Assets      []Asset `json:"assets,omitempty"`
}

type Progress struct {
	Step  string `json:"step"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Speed int64  `json:"speed"`
}

type Config struct {
	Repo           string
	APIBase        string
	WebBase        string
	CurrentVersion string
	WorkDir        string
	AppPath        string
	CLIPath        string
	Client         *http.Client
	SkipPreflight  bool
}

func (c Config) normalized() Config {
	if c.Repo == "" {
		c.Repo = DefaultRepo
	}
	if c.APIBase == "" {
		c.APIBase = DefaultAPIBase
	}
	c.APIBase = strings.TrimRight(c.APIBase, "/")
	if c.WebBase == "" {
		c.WebBase = DefaultWebBase
	}
	c.WebBase = strings.TrimRight(c.WebBase, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 30 * time.Second}
	}
	return c
}

type semver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemver(v string) (semver, bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return semver{}, false
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	var pre string
	if i := strings.IndexByte(v, '-'); i >= 0 {
		pre = v[i+1:]
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return semver{}, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil || maj < 0 {
		return semver{}, false
	}
	min, err := strconv.Atoi(parts[1])
	if err != nil || min < 0 {
		return semver{}, false
	}
	pat := 0
	if len(parts) == 3 {
		pat, err = strconv.Atoi(parts[2])
		if err != nil || pat < 0 {
			return semver{}, false
		}
	}
	return semver{major: maj, minor: min, patch: pat, pre: pre}, true
}

// Newer reports whether candidate is strictly newer than current by SemVer.
func Newer(candidate, current string) bool {
	a, okA := parseSemver(candidate)
	b, okB := parseSemver(current)
	if !okA || !okB {
		return false
	}
	if a.major != b.major {
		return a.major > b.major
	}
	if a.minor != b.minor {
		return a.minor > b.minor
	}
	if a.patch != b.patch {
		return a.patch > b.patch
	}
	if a.pre == b.pre {
		return false
	}
	if a.pre == "" {
		return true
	}
	if b.pre == "" {
		return false
	}
	return a.pre > b.pre
}

func NormalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

// CheckLatest fetches the latest GitHub release. If etag matches (HTTP 304),
// notModified is true and release is nil.
func CheckLatest(ctx context.Context, cfg Config, etag string) (*Release, string, bool, error) {
	cfg = cfg.normalized()
	apiURL := fmt.Sprintf("%s/repos/%s/releases/latest", cfg.APIBase, cfg.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, etag, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "magterm/"+NormalizeVersion(cfg.CurrentVersion))
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := cfg.Client.Do(req)
	if err != nil {
		return checkLatestFallback(ctx, cfg, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return checkLatestFallback(ctx, cfg, fmt.Errorf("GitHub API 限流 (HTTP %d)", resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, etag, false, fmt.Errorf("检查更新失败: HTTP %d", resp.StatusCode)
	}

	var raw struct {
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		Body        string `json:"body"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
		Assets      []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return nil, etag, false, err
	}
	if strings.TrimSpace(raw.TagName) == "" {
		return nil, etag, false, errors.New("未找到有效发布版本号")
	}
	rel := &Release{
		Tag:         strings.TrimSpace(raw.TagName),
		Version:     NormalizeVersion(raw.TagName),
		Name:        strings.TrimSpace(raw.Name),
		Notes:       strings.TrimSpace(raw.Body),
		URL:         strings.TrimSpace(raw.HTMLURL),
		PublishedAt: strings.TrimSpace(raw.PublishedAt),
		Assets:      make([]Asset, 0, len(raw.Assets)),
	}
	for _, a := range raw.Assets {
		rel.Assets = append(rel.Assets, Asset{
			Name: a.Name,
			URL:  a.BrowserDownloadURL,
			Size: a.Size,
		})
	}
	newETag := resp.Header.Get("ETag")
	if newETag == "" {
		newETag = etag
	}
	return rel, newETag, false, nil
}

func checkLatestFallback(ctx context.Context, cfg Config, origErr error) (*Release, string, bool, error) {
	noRedirect := *cfg.Client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	webURL := fmt.Sprintf("%s/%s/releases/latest", cfg.WebBase, cfg.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, webURL, nil)
	if err != nil {
		return nil, "", false, origErr
	}
	req.Header.Set("User-Agent", "magterm/"+NormalizeVersion(cfg.CurrentVersion))
	resp, err := noRedirect.Do(req)
	if err != nil {
		return nil, "", false, origErr
	}
	defer resp.Body.Close()

	loc := resp.Header.Get("Location")
	idx := strings.LastIndex(loc, "/tag/")
	if idx < 0 {
		return nil, "", false, origErr
	}
	tag := strings.TrimSpace(loc[idx+len("/tag/"):])
	if q := strings.IndexAny(tag, "?#/"); q >= 0 {
		tag = tag[:q]
	}
	if tag == "" {
		return nil, "", false, origErr
	}
	dlBase := fmt.Sprintf("%s/%s/releases/download/%s", cfg.WebBase, cfg.Repo, tag)
	rel := &Release{
		Tag:     tag,
		Version: NormalizeVersion(tag),
		Name:    "Magterm " + tag,
		URL:     fmt.Sprintf("%s/%s/releases/tag/%s", cfg.WebBase, cfg.Repo, tag),
		Assets: []Asset{
			{Name: "Magterm-macos-arm64.zip", URL: dlBase + "/Magterm-macos-arm64.zip"},
			{Name: fmt.Sprintf("magterm-windows-%s.zip", runtime.GOARCH), URL: fmt.Sprintf("%s/magterm-windows-%s.zip", dlBase, runtime.GOARCH)},
			{Name: fmt.Sprintf("magterm-%s-%s.tar.gz", runtime.GOOS, runtime.GOARCH), URL: fmt.Sprintf("%s/magterm-%s-%s.tar.gz", dlBase, runtime.GOOS, runtime.GOARCH)},
			{Name: "SHA256SUMS.txt", URL: dlBase + "/SHA256SUMS.txt"},
			{Name: "SHA256SUMS.sig", URL: dlBase + "/SHA256SUMS.sig"},
		},
	}
	return rel, "", false, nil
}

func SelectAsset(rel *Release, goos, goarch string, isAppBundle bool) (Asset, bool) {
	if rel == nil {
		return Asset{}, false
	}
	want := fmt.Sprintf("magterm-%s-%s.tar.gz", goos, goarch)
	if goos == "windows" {
		want = fmt.Sprintf("magterm-windows-%s.zip", goarch)
	} else if goos == "darwin" && goarch == "arm64" && isAppBundle {
		want = "Magterm-macos-arm64.zip"
	}
	for _, a := range rel.Assets {
		if a.Name == want {
			return a, true
		}
	}
	return Asset{}, false
}

func findChecksumAsset(rel *Release) (Asset, bool) {
	if rel == nil {
		return Asset{}, false
	}
	for _, a := range rel.Assets {
		if a.Name == "SHA256SUMS.txt" {
			return a, true
		}
	}
	return Asset{}, false
}

func ParseSHA256Sums(r io.Reader) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		name = filepath.Base(name)
		if len(sum) == 64 {
			out[name] = sum
		}
	}
	return out
}

func DownloadAndVerify(ctx context.Context, cfg Config, rel *Release, isAppBundle bool, onProgress func(Progress)) (_ string, retErr error) {
	cfg = cfg.normalized()
	asset, ok := SelectAsset(rel, runtime.GOOS, runtime.GOARCH, isAppBundle)
	if !ok {
		return "", fmt.Errorf("未找到适配当前平台 (%s/%s) 的安装包", runtime.GOOS, runtime.GOARCH)
	}
	if cfg.WorkDir == "" {
		return "", errors.New("缺少升级工作目录")
	}
	if !stageVersion.MatchString(rel.Version) {
		return "", errors.New("invalid release version path")
	}
	cache := filepath.Join(cfg.WorkDir, "updates")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", err
	}
	if st, err := os.Lstat(cache); err != nil || !st.IsDir() {
		return "", errors.New("updates is not a real directory")
	}
	versionRoot := filepath.Join(cache, rel.Version)
	if err := os.MkdirAll(versionRoot, 0700); err != nil {
		return "", err
	}
	if st, err := os.Lstat(versionRoot); err != nil || !st.IsDir() {
		return "", errors.New("version cache is not a real directory")
	}
	stageRoot, err := os.MkdirTemp(versionRoot, "attempt-")
	if err != nil {
		return "", err
	}
	verified := false
	defer func() {
		if !verified {
			if e := os.RemoveAll(stageRoot); e != nil {
				retErr = errors.Join(retErr, fmt.Errorf("staging cleanup: %w", e))
			}
			_ = os.Remove(versionRoot) // only if empty; never delete another attempt
		}
	}()

	archivePath := filepath.Join(stageRoot, asset.Name)
	dlClient := *cfg.Client
	if dlClient.Timeout < 10*time.Minute {
		dlClient.Timeout = 10 * time.Minute
	}

	gotHash, err := downloadFile(ctx, &dlClient, asset.URL, archivePath, asset.Size, onProgress)
	if err != nil {
		return "", err
	}

	if onProgress != nil {
		onProgress(Progress{Step: "verifying", Done: asset.Size, Total: asset.Size})
	}
	if _, ok := findChecksumAsset(rel); !ok {
		return "", errors.New("发布缺少 SHA256SUMS.txt，拒绝升级")
	}
	if sumAsset, hasSums := findChecksumAsset(rel); hasSums {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumAsset.URL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", "magterm/"+NormalizeVersion(cfg.CurrentVersion))
		resp, err := cfg.Client.Do(req)
		if err != nil {
			return "", fmt.Errorf("下载 SHA256SUMS.txt 失败: %w", err)
		}
		manifest, readErr := io.ReadAll(io.LimitReader(resp.Body, (256<<10)+1))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("获取 SHA256SUMS.txt 失败: HTTP %d", resp.StatusCode)
		}
		if readErr != nil || len(manifest) > 256<<10 {
			return "", errors.New("无效发布校验清单")
		}
		var signature Asset
		for _, a := range rel.Assets {
			if a.Name == "SHA256SUMS.sig" {
				signature = a
				break
			}
		}
		// Historical public releases predate the detached signature. New releases
		// must not silently downgrade verification to unsigned checksums.
		if Newer(rel.Version, "1.0.11") {
			if signature.URL == "" {
				return "", errors.New("发布缺少独立签名，拒绝升级")
			}
			req, e := http.NewRequestWithContext(ctx, http.MethodGet, signature.URL, nil)
			if e != nil {
				return "", e
			}
			sr, e := cfg.Client.Do(req)
			if e != nil {
				return "", e
			}
			sig, e := io.ReadAll(io.LimitReader(sr.Body, 4097))
			sr.Body.Close()
			if e != nil || sr.StatusCode != 200 || len(sig) > 4096 {
				return "", errors.New("无法读取发布签名")
			}
			if e = signing.Verify(manifest, sig, rel.Version); e != nil {
				return "", fmt.Errorf("发布签名校验失败: %w", e)
			}
		}
		sums := ParseSHA256Sums(strings.NewReader(string(manifest)))
		wantHash, found := sums[asset.Name]
		if !found {
			return "", fmt.Errorf("SHA256SUMS.txt 中缺少 %s 的校验值", asset.Name)
		}
		if !strings.EqualFold(gotHash, wantHash) {
			return "", fmt.Errorf("安装包 SHA-256 校验失败: got %s, want %s", gotHash, wantHash)
		}
	}

	if onProgress != nil {
		onProgress(Progress{Step: "unpacking", Done: asset.Size, Total: asset.Size})
	}
	unpackDir := filepath.Join(stageRoot, "unpacked")
	if err := os.MkdirAll(unpackDir, 0755); err != nil {
		return "", err
	}

	var stagedTarget string
	var binaryToTest string
	if strings.HasSuffix(asset.Name, ".zip") {
		if err := unpackZip(ctx, archivePath, unpackDir); err != nil {
			return "", fmt.Errorf("解压安装包失败: %w", err)
		}
		if runtime.GOOS == "windows" || !isAppBundle {
			binName := "magterm"
			if runtime.GOOS == "windows" {
				binName = "magterm.exe"
			}
			found, err := findBinary(unpackDir, binName)
			if err != nil {
				return "", err
			}
			stagedTarget = found
			binaryToTest = found
		} else {
			stagedTarget = filepath.Join(unpackDir, "Magterm.app")
			binaryToTest = filepath.Join(stagedTarget, "Contents", "MacOS", "magterm")
		}
	} else if strings.HasSuffix(asset.Name, ".tar.gz") {
		if err := unpackTarGz(archivePath, unpackDir); err != nil {
			return "", fmt.Errorf("解压安装包失败: %w", err)
		}
		found, err := findBinary(unpackDir, "magterm")
		if err != nil {
			return "", err
		}
		stagedTarget = found
		binaryToTest = found
	} else {
		return "", fmt.Errorf("不支持的安装包格式: %s", asset.Name)
	}

	if _, err := os.Stat(binaryToTest); err != nil {
		return "", fmt.Errorf("解压后未找到可执行文件: %w", err)
	}
	if isAppBundle && cfg.AppPath != "" && runtime.GOOS == "darwin" {
		if e := verifyAppIdentity(ctx, cfg.AppPath, stagedTarget); e != nil {
			return "", e
		}
	}
	if !cfg.SkipPreflight {
		if onProgress != nil {
			onProgress(Progress{Step: "preflight", Done: asset.Size, Total: asset.Size})
		}
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(pctx, binaryToTest, "--version").CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("新版本预检失败: %s (%w)", strings.TrimSpace(string(out)), err)
		}
		gotVer := NormalizeVersion(string(out))
		if gotVer != rel.Version {
			return "", fmt.Errorf("新版本预检版本不匹配: 期望 %s, 实际 %s", rel.Version, gotVer)
		}
	}

	verified = true
	return stagedTarget, nil
}

// Only ad-hoc code is version-bound. Certificate-signed apps, including
// community identities without an Apple TeamIdentifier, must retain their
// designated requirement across automatic updates.
func isAdHocSignature(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "Signature=adhoc" {
			return true
		}
	}
	return false
}

func verifyAppIdentity(ctx context.Context, current, candidate string) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, e := exec.CommandContext(c, "/usr/bin/codesign", "--verify", "--deep", "--strict", candidate).CombinedOutput(); e != nil {
		return errors.New("新应用签名完整性校验失败")
	}
	raw, e := exec.CommandContext(c, "/usr/bin/codesign", "-d", "--verbose=4", current).CombinedOutput()
	if e != nil {
		return errors.New("无法确认当前应用签名")
	}
	if isAdHocSignature(string(raw)) {
		return nil
	}
	raw, e = exec.CommandContext(c, "/usr/bin/codesign", "-d", "-r-", current).CombinedOutput()
	if e != nil {
		return errors.New("无法读取当前应用 designated requirement")
	}
	requirement := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "designated => ") {
			requirement = strings.TrimPrefix(line, "designated => ")
		}
	}
	if requirement == "" {
		return errors.New("当前签名缺少 designated requirement")
	}
	if _, e = exec.CommandContext(c, "/usr/bin/codesign", "--verify", "--deep", "--strict", "-R="+requirement, candidate).CombinedOutput(); e != nil {
		return errors.New("发布包与当前应用签名身份不一致；需要一次手动安装迁移，可能需要重新授权辅助功能")
	}
	return nil
}

func downloadFile(ctx context.Context, client *http.Client, url, dest string, expectedSize int64, onProgress func(Progress)) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	total := resp.ContentLength
	if total <= 0 {
		total = expectedSize
	}

	tmp := dest + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	buf := make([]byte, 32*1024)
	var done int64
	start := time.Now()
	lastReport := time.Time{}

	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				_ = os.Remove(tmp)
				return "", werr
			}
			_, _ = hasher.Write(buf[:n])
			done += int64(n)
			if onProgress != nil && (lastReport.IsZero() || time.Since(lastReport) >= 150*time.Millisecond) {
				elapsed := time.Since(start).Seconds()
				var speed int64
				if elapsed > 0.05 {
					speed = int64(float64(done) / elapsed)
				}
				onProgress(Progress{Step: "downloading", Done: done, Total: total, Speed: speed})
				lastReport = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			_ = os.Remove(tmp)
			return "", rerr
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if onProgress != nil {
		onProgress(Progress{Step: "downloading", Done: done, Total: total})
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func unpackZip(ctx context.Context, src, dst string) error {
	if runtime.GOOS == "darwin" {
		if ditto, err := exec.LookPath("ditto"); err == nil {
			out, err := exec.CommandContext(ctx, ditto, "-xk", src, dst).CombinedOutput()
			if err == nil {
				return nil
			}
			return fmt.Errorf("ditto: %s: %w", strings.TrimSpace(string(out)), err)
		}
	}
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()
	cleanDst := filepath.Clean(dst) + string(os.PathSeparator)
	for _, f := range zr.File {
		target := filepath.Join(dst, f.Name)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), cleanDst) && filepath.Clean(target) != filepath.Clean(dst) {
			return fmt.Errorf("非法压缩包路径: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, f.Mode()); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode()
		if mode == 0 {
			mode = 0644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func unpackTarGz(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanDst := filepath.Clean(dst) + string(os.PathSeparator)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dst, hdr.Name)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), cleanDst) && filepath.Clean(target) != filepath.Clean(dst) {
			return fmt.Errorf("非法压缩包路径: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode)
			if mode == 0 {
				mode = 0644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
}

func findBinary(root, name string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if d.Name() == name {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("解压目录中未找到 %s", name)
	}
	return found, nil
}

// SwapAtomic replaces targetPath with stagedPath atomically using a sibling .bak
// backup so running processes keep their original inode without Mach-O CS_INVALID.
func SwapAtomic(stagedPath, targetPath string) (string, error) {
	parent := filepath.Dir(targetPath)
	base := filepath.Base(targetPath)
	sibling := filepath.Join(parent, "."+base+".new")
	backup := filepath.Join(parent, "."+base+".bak")

	_ = os.RemoveAll(sibling)
	if err := movePath(stagedPath, sibling); err != nil {
		return "", fmt.Errorf("准备新版本路径失败: %w", err)
	}
	hadOld := false
	if _, err := os.Stat(targetPath); err == nil {
		hadOld = true
		if rmErr := os.RemoveAll(backup); rmErr != nil {
			backup = fmt.Sprintf("%s.%d.bak", filepath.Join(parent, "."+base), time.Now().UnixMilli())
		}
		if err := os.Rename(targetPath, backup); err != nil {
			_ = os.RemoveAll(sibling)
			return "", fmt.Errorf("备份当前版本失败: %w", err)
		}
	}
	if err := os.Rename(sibling, targetPath); err != nil {
		if hadOld {
			_ = os.Rename(backup, targetPath)
		}
		_ = os.RemoveAll(sibling)
		return "", fmt.Errorf("替换目标路径失败: %w", err)
	}
	if !hadOld {
		return "", nil
	}
	return backup, nil
}

func Rollback(backupPath, targetPath string) error {
	if backupPath == "" {
		return nil
	}
	if _, err := os.Stat(backupPath); err != nil {
		return err
	}
	_ = os.RemoveAll(targetPath)
	return os.Rename(backupPath, targetPath)
}

func movePath(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Cross-filesystem fallback (e.g. ~/.magterm -> /Applications on different volume).
	if runtime.GOOS == "darwin" {
		if ditto, err := exec.LookPath("ditto"); err == nil {
			if out, err := exec.Command(ditto, src, dst).CombinedOutput(); err != nil {
				return fmt.Errorf("ditto: %s: %w", strings.TrimSpace(string(out)), err)
			}
			return os.RemoveAll(src)
		}
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("跨卷移动目录不受支持")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}
