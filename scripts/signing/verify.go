// Package signing is the public verification root for official releases.
// The private signing identity exists only in the release workflow.
package signing

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"strings"
)

//go:embed community.pem
var certificate []byte

func publicKey() (*rsa.PublicKey, error) {
	block, _ := pem.Decode(certificate)
	if block == nil {
		return nil, errors.New("invalid embedded release certificate")
	}
	cert, e := x509.ParseCertificate(block.Bytes)
	if e != nil {
		return nil, e
	}
	k, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("release key must be RSA")
	}
	return k, nil
}
func PublicKeyPEM() (string, error) {
	k, e := publicKey()
	if e != nil {
		return "", e
	}
	b, e := x509.MarshalPKIXPublicKey(k)
	if e != nil {
		return "", e
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: b})), nil
}
func verify(k *rsa.PublicKey, manifest, sig []byte, version string) error {
	if !strings.HasPrefix(string(manifest), "# magterm release v"+version+"\n") {
		return errors.New("signed manifest version mismatch")
	}
	h := sha256.Sum256(manifest)
	return rsa.VerifyPKCS1v15(k, crypto.SHA256, h[:], sig)
}
func Verify(manifest, sig []byte, version string) error {
	k, e := publicKey()
	if e != nil {
		return e
	}
	return verify(k, manifest, sig, version)
}
