package relay

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var ErrPeerFingerprintMismatch = errors.New("e2ee peer certificate fingerprint mismatch")

// Identity holds an Ed25519 TLS 1.3 keypair and its pinned SHA-256 fingerprint.
type Identity struct {
	Cert        tls.Certificate
	Fingerprint string // "fp_<64 hex>"
	PublicKeyID string // "pk_<64 hex>"
}

// GenerateIdentity creates a fresh Ed25519 certificate for mutual-auth TLS 1.3 E2EE.
func GenerateIdentity(commonName string) (Identity, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return Identity{}, err
	}
	return GenerateIdentityFromSeed(commonName, seed)
}

// GenerateIdentityFromSeed deterministically derives the Ed25519 keypair from a
// 32-byte seed while generating a fresh X.509 wrapper certificate. Its PublicKeyID
// ("pk_<hex>") is deterministic and can be pinned out-of-band in single-use invites.
func GenerateIdentityFromSeed(commonName string, seed []byte) (Identity, error) {
	if len(seed) != ed25519.SeedSize {
		return Identity{}, fmt.Errorf("invalid ed25519 seed length %d", len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return Identity{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-5 * time.Minute),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return Identity{}, err
	}
	sum := sha256.Sum256(der)
	return Identity{
		Cert: tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		},
		Fingerprint: "fp_" + hex.EncodeToString(sum[:]),
		PublicKeyID: "pk_" + hex.EncodeToString(pub),
	}, nil
}

func verifyPinnedFingerprint(expectedPin string) func([][]byte, [][]*x509.Certificate) error {
	expectedPin = strings.TrimSpace(expectedPin)
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 || expectedPin == "" {
			return ErrPeerFingerprintMismatch
		}
		if strings.HasPrefix(expectedPin, "pk_") {
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("%w: parse cert: %v", ErrPeerFingerprintMismatch, err)
			}
			pub, ok := cert.PublicKey.(ed25519.PublicKey)
			if !ok {
				return fmt.Errorf("%w: peer key is not ed25519", ErrPeerFingerprintMismatch)
			}
			got := "pk_" + hex.EncodeToString(pub)
			if subtle.ConstantTimeCompare([]byte(got), []byte(expectedPin)) != 1 {
				return fmt.Errorf("%w: got %s want %s", ErrPeerFingerprintMismatch, got, expectedPin)
			}
			return nil
		}
		sum := sha256.Sum256(rawCerts[0])
		prefix := "fp_"
		if strings.HasPrefix(expectedPin, "sfp_") {
			prefix = "sfp_"
		}
		got := prefix + hex.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(got), []byte(expectedPin)) != 1 {
			return fmt.Errorf("%w: got %s want %s", ErrPeerFingerprintMismatch, got, expectedPin)
		}
		return nil
	}
}

// WrapServerE2EE establishes a mutual-auth TLS 1.3 E2EE session (Endpoint side)
// over an untrusted relay stream, pinning the Controller's certificate fingerprint.
func WrapServerE2EE(conn net.Conn, self Identity, expectedControllerFP string) (*tls.Conn, error) {
	minVer := uint16(tls.VersionTLS13)
	if strings.HasPrefix(expectedControllerFP, "fp_") {
		minVer = tls.VersionTLS12
	}
	cfg := &tls.Config{
		MinVersion:            minVer,
		MaxVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{self.Cert},
		ClientAuth:            tls.RequireAnyClientCert,
		VerifyPeerCertificate: verifyPinnedFingerprint(expectedControllerFP),
	}
	tc := tls.Server(conn, cfg)
	if err := tc.Handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tc, nil
}

// WrapClientE2EE establishes a mutual-auth TLS 1.3 E2EE session (Controller side)
// over an untrusted relay stream, pinning the Endpoint's certificate fingerprint or PublicKeyID.
func WrapClientE2EE(conn net.Conn, self Identity, expectedEndpointPin string) (*tls.Conn, error) {
	minVer := uint16(tls.VersionTLS13)
	if strings.HasPrefix(expectedEndpointPin, "fp_") {
		minVer = tls.VersionTLS12
	}
	cfg := &tls.Config{
		MinVersion:            minVer,
		MaxVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{self.Cert},
		InsecureSkipVerify:    true, // Verified strictly via VerifyPeerCertificate SHA-256 / Ed25519 pin
		VerifyPeerCertificate: verifyPinnedFingerprint(expectedEndpointPin),
	}
	tc := tls.Client(conn, cfg)
	if err := tc.Handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tc, nil
}

// GenerateP256PEM generates a universal ECDSA P-256 TLS keypair (compatible with Go, OpenSSL, LibreSSL, and Node.js).
func GenerateP256PEM(commonName string) (certPEM, keyPEM []byte, fp string, id Identity, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, "", Identity{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, "", Identity{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, "", Identity{}, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, "", Identity{}, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	sum := sha256.Sum256(der)
	fp = "fp_" + hex.EncodeToString(sum[:])
	id = Identity{
		Cert:        tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv},
		Fingerprint: fp,
	}
	return certPEM, keyPEM, fp, id, nil
}

func IdentityFromPEM(certPEM, keyPEM []byte) (Identity, error) {
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || len(c.Certificate) == 0 {
		return Identity{}, fmt.Errorf("invalid PEM keypair: %w", err)
	}
	sum := sha256.Sum256(c.Certificate[0])
	return Identity{Cert: c, Fingerprint: "fp_" + hex.EncodeToString(sum[:])}, nil
}

func LoadOrCreateP256Identity(path, commonName string) (Identity, error) {
	if raw, err := os.ReadFile(path); err == nil {
		var saved struct {
			Cert string `json:"cert"`
			Key  string `json:"key"`
		}
		if json.Unmarshal(raw, &saved) == nil {
			if id, err := IdentityFromPEM([]byte(saved.Cert), []byte(saved.Key)); err == nil {
				return id, nil
			}
		}
	}
	cPEM, kPEM, _, id, err := GenerateP256PEM(commonName)
	if err != nil {
		return Identity{}, err
	}
	if path != "" {
		_ = os.MkdirAll(filepath.Dir(path), 0700)
		raw, _ := json.Marshal(map[string]string{"cert": string(cPEM), "key": string(kPEM)})
		_ = os.WriteFile(path, raw, 0600)
	}
	return id, nil
}

// WrapScriptClientE2EE establishes a server-pinned TLS session to a script-runtime
// Endpoint whose certificate SHA-256 ("sfp_<hex>") was signed by its Ed25519 key.
func WrapScriptClientE2EE(conn net.Conn, expectedScriptPin string) (*tls.Conn, error) {
	cfg := &tls.Config{
		MinVersion:            tls.VersionTLS12,
		MaxVersion:            tls.VersionTLS13,
		InsecureSkipVerify:    true,
		VerifyPeerCertificate: verifyPinnedFingerprint(expectedScriptPin),
	}
	tc := tls.Client(conn, cfg)
	if err := tc.Handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tc, nil
}
