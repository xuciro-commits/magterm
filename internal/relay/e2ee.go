package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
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
		got := "fp_" + hex.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(got), []byte(expectedPin)) != 1 {
			return fmt.Errorf("%w: got %s want %s", ErrPeerFingerprintMismatch, got, expectedPin)
		}
		return nil
	}
}

// WrapServerE2EE establishes a mutual-auth TLS 1.3 E2EE session (Endpoint side)
// over an untrusted relay stream, pinning the Controller's certificate fingerprint.
func WrapServerE2EE(conn net.Conn, self Identity, expectedControllerFP string) (*tls.Conn, error) {
	cfg := &tls.Config{
		MinVersion:            tls.VersionTLS13,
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
	cfg := &tls.Config{
		MinVersion:            tls.VersionTLS13,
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
