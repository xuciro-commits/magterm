package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Relay addresses may carry an explicitly trusted Ed25519 public key in the
// fragment. It is signed inside the join ticket, never sent on the HTTP wire.
// Ordinary HTTPS keeps the platform trust store; HTTP remains loopback-only.
func ParseAddress(raw string) (*url.URL, string, error) {
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.RawFragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, "", errors.New("无效中继地址")
	}
	pin := u.Fragment
	if pin != "" {
		b, e := hex.DecodeString(strings.TrimPrefix(pin, "pk_"))
		if u.Scheme != "https" || !strings.HasPrefix(pin, "pk_") || e != nil || len(b) != ed25519.PublicKeySize || pin != strings.ToLower(pin) {
			return nil, "", errors.New("无效中继公钥")
		}
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()) != nil && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, "", errors.New("公网中继必须使用 HTTPS")
	}
	u.Fragment = ""
	u.Path = ""
	u.RawPath = ""
	return u, pin, nil
}

func ValidateAddress(raw string) (string, error) {
	u, pin, e := ParseAddress(raw)
	if e != nil {
		return "", e
	}
	u.Fragment = pin
	return u.String(), nil
}

// Only the explicitly supplied pin replaces PKI verification, never an
// unchecked TLS connection. The normal inner endpoint TLS remains unchanged.
func outerTLSConfig(host, pin string) *tls.Config {
	c := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if pin != "" {
		c.MinVersion = tls.VersionTLS13
		c.InsecureSkipVerify = true
		c.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return ErrPeerFingerprintMismatch
			}
			cert := cs.PeerCertificates[0]
			if time.Now().Before(cert.NotBefore) || time.Now().After(cert.NotAfter) {
				return errors.New("中继证书已过期或尚未生效")
			}
			return verifyPinnedFingerprint(pin)([][]byte{cert.Raw}, nil)
		}
	}
	return c
}
func HTTPClient(raw string, timeout time.Duration) (*http.Client, string, error) {
	u, pin, e := ParseAddress(raw)
	if e != nil {
		return nil, "", e
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = outerTLSConfig(u.Hostname(), pin)
	// Match upgraded stream dialing and avoid an environment proxy learning pins.
	tr.Proxy = nil
	tr.DisableKeepAlives = true
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, u.String(), nil
}

// ManagedTLS uses one persistent key, with automatically renewed certificate
// wrappers. A missing/corrupt existing key is not silently replaced.
type ManagedTLS struct {
	mu       sync.Mutex
	key      FabricKey
	cert     *tls.Certificate
	p256Cert *tls.Certificate
	renew    time.Time
}

func OpenManagedTLS(dir string) (*ManagedTLS, error) {
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	info, e := os.Lstat(dir)
	if e != nil {
		return nil, e
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("中继密钥目录权限不安全")
	}
	file := filepath.Join(dir, "seed")
	info, e = os.Lstat(file)
	if os.IsNotExist(e) {
		// A previous published identity is evidence of loss; do not create a new key.
		if _, err := os.Lstat(filepath.Join(dir, "public-pin")); !os.IsNotExist(err) {
			return nil, errors.New("中继私钥缺失；必须恢复原密钥或显式重新建立信任")
		}
		seed := make([]byte, ed25519.SeedSize)
		if _, e = rand.Read(seed); e != nil {
			return nil, e
		}
		f, e := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, e
		}
		_, e = f.Write(seed)
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e == nil {
			e = ce
		}
		if e != nil {
			return nil, e
		}
		info, e = os.Lstat(file)
	}
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("不安全的中继密钥文件权限")
	}
	b, e := os.ReadFile(file)
	if e != nil {
		return nil, e
	}
	k, e := FabricKeyFromSeed(b)
	if e != nil {
		return nil, e
	}
	m := &ManagedTLS{key: k}
	if _, e = m.GetCertificate(nil); e != nil {
		return nil, e
	}
	// Only the public pin is written for the authenticated SSH deployment client.
	pinPath := filepath.Join(dir, "public-pin")
	if existing, err := os.ReadFile(pinPath); err == nil {
		if strings.TrimSpace(string(existing)) != k.PublicKeyID {
			return nil, errors.New("中继密钥与原公钥不匹配")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	} else {
		f, e := os.CreateTemp(dir, ".pin-")
		if e != nil {
			return nil, e
		}
		defer os.Remove(f.Name())
		_, e = f.WriteString(k.PublicKeyID + "\n")
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e == nil {
			e = ce
		}
		if e == nil {
			e = os.Rename(f.Name(), pinPath)
		}
		if e != nil {
			return nil, e
		}
	}
	return m, nil
}
func (m *ManagedTLS) Pin() string { return m.key.PublicKeyID }
func (m *ManagedTLS) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cert == nil || !time.Now().Before(m.renew) {
		identity, e := m.key.TLSIdentity("magterm-public-relay")
		if e != nil {
			return nil, e
		}
		cert, e := x509.ParseCertificate(identity.Cert.Certificate[0])
		if e != nil {
			return nil, e
		}
		_, _, _, p256ID, e := GenerateP256PEM("magterm-public-relay")
		if e != nil {
			return nil, e
		}
		m.cert = &identity.Cert
		m.p256Cert = &p256ID.Cert
		m.renew = cert.NotAfter.Add(-30 * 24 * time.Hour)
	}
	if hello != nil && len(hello.SignatureSchemes) > 0 && !slices.Contains(hello.SignatureSchemes, tls.Ed25519) {
		return m.p256Cert, nil
	}
	return m.cert, nil
}
func (m *ManagedTLS) Config() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: m.GetCertificate, NextProtos: []string{"http/1.1"}}
}
