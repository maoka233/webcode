package deploy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstallationIdentityLockAndRecovery(t *testing.T) {
	p := fixtureProfile(t)
	s, unlock, e := openState(p)
	if e != nil {
		t.Fatal(e)
	}
	id := s.InstallationID
	if id == "" || s.Schema != 1 {
		t.Fatal("missing persistent identity")
	}
	if _, _, e = openState(p); e == nil {
		t.Fatal("concurrent installer accepted")
	}
	s.Phase = "creating_tunnel"
	s.TunnelName = "owned-name"
	if e = s.save(); e != nil {
		t.Fatal(e)
	}
	unlock()
	again, unlock, e := openState(p)
	if e != nil {
		t.Fatal(e)
	}
	unlock()
	if again.InstallationID != id || again.Phase != "creating_tunnel" || again.TunnelName != "owned-name" {
		t.Fatal("interrupted installation not recovered")
	}
	other := p
	other.PublicURL = "https://different.example.test"
	if _, _, e = openState(other); e == nil {
		t.Fatal("old installation retargeted")
	}
	if _, e = loadState(p.Directory); e != nil {
		t.Fatal(e)
	}
}

func TestNonemptyDirectoryNotAdoptedAndPointersValidated(t *testing.T) {
	p := fixtureProfile(t)
	os.Mkdir(p.Directory, 0700)
	sentinel := filepath.Join(p.Directory, "unrelated")
	os.WriteFile(sentinel, []byte("preserve"), 0600)
	if _, _, e := openState(p); e == nil {
		t.Fatal("nonempty unowned directory adopted")
	}
	b, _ := os.ReadFile(sentinel)
	if string(b) != "preserve" {
		t.Fatal("unrelated file changed")
	}
	if _, e := loadRuntime(p.Directory, "../outside"); e == nil {
		t.Fatal("invalid revision read")
	}
	if _, e := loadRuntime(p.Directory, "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"); e == nil {
		t.Fatal("nonhex revision read")
	}
}

func TestJournalDoesNotContainCredentialValues(t *testing.T) {
	p := fixtureProfile(t)
	s, u, e := openState(p)
	if e != nil {
		t.Fatal(e)
	}
	defer u()
	if e = saveTunnelToken(s, "fixture-value-not-a-real-token"); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(filepath.Join(p.Directory, "installation.json"))
	if containsBytes(b, []byte("fixture-value-not-a-real-token")) {
		t.Fatal("token leaked into journal")
	}
}

func containsBytes(a, b []byte) bool {
	for i := 0; i+len(b) <= len(a); i++ {
		same := true
		for j := range b {
			if a[i+j] != b[j] {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	return false
}
