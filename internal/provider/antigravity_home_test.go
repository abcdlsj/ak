package provider

import (
	"os"
	"path/filepath"
	"testing"
)

// The mirror is the whole trick: a home that reaches everything the real one
// does but the login keychain, so agy finds no keyring and keeps its credential
// in the provider's own directory.
func TestMirrorAntigravityHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mirror, ok := AntigravityHome()
	if !ok {
		t.Skip("a home without the login keychain is a macOS launch")
	}
	files := []string{
		".gitconfig",
		".local/bin/agy",
		".local/share/ak/agy/work",
		"Library/Caches/thing",
		"Library/Keychains/login.keychain-db",
	}
	for _, f := range files {
		path := filepath.Join(home, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := MirrorAntigravityHome(); err != nil {
		t.Fatal(err)
	}

	// Everything a session reaches is the file it always was.
	for _, f := range []string{".gitconfig", ".local/bin/agy", ".local/share/ak/agy/work", "Library/Caches/thing"} {
		got, err := filepath.EvalSymlinks(filepath.Join(mirror, f))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if want, _ := filepath.EvalSymlinks(filepath.Join(home, f)); got != want {
			t.Errorf("%s = %s, want %s", f, got, want)
		}
	}
	// The keychain is the one thing it does not, and the mirror does not lead
	// back into itself through the links it makes.
	for _, f := range []string{AntigravityHomeKeychain(mirror), filepath.Join(".local", "share", "ak", "agy-home")} {
		if _, err := os.Lstat(filepath.Join(mirror, f)); err == nil {
			t.Errorf("%s is reachable from the mirror", f)
		}
	}

	// A session's own file survives the next launch, and one laid inside a
	// session changes nothing.
	own := filepath.Join(mirror, ".session-thing")
	if err := os.WriteFile(own, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MirrorAntigravityHome(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(own); err != nil {
		t.Errorf("a session's own file was replaced: %v", err)
	}
	t.Setenv("HOME", mirror)
	if err := MirrorAntigravityHome(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mirror, ".local", "share", "ak", "agy-home")); err == nil {
		t.Error("a mirror laid inside a session recreated itself")
	}
}

// An ak that laid the mirror down before it took the chain apart left a link
// from the mirror back to itself; the next launch takes it away.
func TestMirrorAntigravityHomeRemovesItsOwnLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mirror, ok := AntigravityHome()
	if !ok {
		t.Skip("a home without the login keychain is a macOS launch")
	}
	for _, f := range []string{"Library/Keychains/login.keychain-db", ".local/share/ak/agy/work"} {
		path := filepath.Join(home, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self := filepath.Join(mirror, ".local", "share", "ak", "agy-home")
	if err := os.MkdirAll(filepath.Dir(self), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mirror, self); err != nil {
		t.Fatal(err)
	}
	if err := MirrorAntigravityHome(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(self); err == nil {
		t.Error("the mirror still links back to itself")
	}
}
