package release

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	dir := t.TempDir()
	key, err := NewFileKey(filepath.Join(dir, "release.key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileKey(filepath.Join(dir, "release.key")); err == nil {
		t.Error("NewFileKey overwrote an existing key")
	}
	loaded, err := LoadFileKey(filepath.Join(dir, "release.key"))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := LoadPublic(filepath.Join(dir, "release.key.pub"))
	if err != nil || KeyID(pub) != KeyID(key.Public()) || KeyID(loaded.Public()) != KeyID(pub) {
		t.Fatalf("public key round trip: %v", err)
	}

	bin := filepath.Join(dir, "workfarm.exe")
	os.WriteFile(bin, []byte("binary"), 0o755)
	st := Store{Dir: filepath.Join(dir, "releases")}
	r, err := st.Add(loaded, Manifest{Kind: KindDaemon, Version: "0.4.0", OS: "windows", Arch: "amd64"}, bin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Add(loaded, Manifest{Kind: KindDaemon, Version: "0.4.0", OS: "windows", Arch: "amd64"}, bin); err == nil {
		t.Error("the same release was added twice")
	}
	if _, err := st.Add(loaded, Manifest{Kind: KindDaemon, Version: "0.4.0-dev", OS: "windows", Arch: "amd64"}, bin); err == nil {
		t.Error("a pre-release version was signed")
	}
	st.Add(loaded, Manifest{Kind: KindDaemon, Version: "0.10.0", OS: "windows", Arch: "amd64"}, bin)
	if l, ok := st.Latest(KindDaemon, "windows", "amd64"); !ok || l.Manifest.Version != "0.10.0" {
		t.Errorf("Latest = %+v", l.Manifest)
	}
	m, err := VerifyManifest(pub, r.Doc, r.Sig)
	if err != nil || m.Size != 6 || m.Version != "0.4.0" {
		t.Fatalf("verify: %+v, %v", m, err)
	}

	// Another key, a changed manifest, a rollback signature: all refused.
	other, _ := NewFileKey(filepath.Join(dir, "other.key"))
	if _, err := VerifyManifest(other.Public(), r.Doc, r.Sig); err == nil {
		t.Error("another key's daemon accepted the release")
	}
	bad := append([]byte{}, r.Doc...)
	bad[len(bad)-2] ^= 1
	if _, err := VerifyManifest(pub, bad, r.Sig); err == nil {
		t.Error("a changed manifest verified")
	}
	if _, err := VerifyManifest(nil, r.Doc, r.Sig); err == nil {
		t.Error("verified with no key")
	}
	now := time.Now()
	doc, sig, _ := SignRollback(loaded, Rollback{DaemonID: "abc", Target: "0.3.0", Issued: now})
	if _, err := VerifyManifest(pub, doc, sig); err == nil {
		t.Error("a rollback signature passed as a release")
	}
	if _, err := VerifyRollback(pub, "abc", doc, sig, now); err != nil {
		t.Errorf("rollback: %v", err)
	}
	if _, err := VerifyRollback(pub, "other", doc, sig, now); err == nil {
		t.Error("a rollback for another daemon was accepted")
	}
	if _, err := VerifyRollback(pub, "abc", doc, sig, now.Add(2*time.Hour)); err == nil {
		t.Error("an expired rollback was accepted")
	}
	if _, err := VerifyRollback(pub, "abc", r.Doc, r.Sig, now); err == nil {
		t.Error("a release signature passed as a rollback")
	}
}
