package release

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"
)

func TestStoreKey(t *testing.T) {
	name := fmt.Sprintf("workfarm-test-%d", time.Now().UnixNano())
	k, err := CreateStoreKey(name, false) // unprotected: no dialog in tests
	if err != nil {
		t.Fatal(err)
	}
	defer DeleteStoreKey(name)
	if _, err := CreateStoreKey(name, false); err == nil {
		t.Error("created the same key twice")
	}
	s, err := OpenSigner("store:" + name)
	if err != nil {
		t.Fatal(err)
	}
	if KeyID(s.Public()) != KeyID(k.Public()) {
		t.Fatal("the reopened key differs")
	}
	d := sha256.Sum256([]byte("doc"))
	sig, err := s.Sign(d[:])
	if err != nil {
		t.Fatal(err)
	}
	if !ecdsa.VerifyASN1(k.Public(), d[:], sig) {
		t.Fatal("a key store signature does not verify with plain ECDSA")
	}
	doc, msig, err := SignManifest(s, Manifest{Kind: KindDaemon, Version: "1.2.3", OS: "windows", Arch: "amd64", SHA256: fmt.Sprintf("%064d", 0), Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyManifest(k.Public(), doc, msig); err != nil {
		t.Fatal(err)
	}
	if err := DeleteStoreKey(name); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSigner("store:" + name); err == nil {
		t.Error("a deleted key opened")
	}
}
