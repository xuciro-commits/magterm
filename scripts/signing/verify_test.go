package signing

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"testing"
)

func TestManifestSignature(t *testing.T) {
	if k, e := publicKey(); e != nil || k.N.BitLen() < 2048 {
		t.Fatal("invalid release root", e)
	}
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	manifest := []byte("# magterm release v1.0.12\nfixture\n")
	h := sha256.Sum256(manifest)
	sig, e := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
	if e != nil {
		t.Fatal(e)
	}
	if e = verify(&key.PublicKey, manifest, sig, "1.0.12"); e != nil {
		t.Fatal(e)
	}
	if e = verify(&key.PublicKey, manifest, sig, "1.0.13"); e == nil {
		t.Fatal("version replay accepted")
	}
	manifest[len(manifest)-2] ^= 1
	if e = verify(&key.PublicKey, manifest, sig, "1.0.12"); e == nil {
		t.Fatal("tamper accepted")
	}
}
