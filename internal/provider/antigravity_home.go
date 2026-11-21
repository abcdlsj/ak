package provider

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// AntigravityHomeEnv is the home an antigravity launch runs in.
const AntigravityHomeEnv = "HOME"

// The mirror leaves this directory of the real home out: it is where macOS keeps
// the login keychain.
const (
	AntigravityLibraryDir  = "Library"
	AntigravityKeychainDir = "Keychains"
)

// AntigravityHome is the home an antigravity launch runs in on macOS: a mirror
// of the real home that leaves the login keychain out.
//
// agy keeps its OAuth credential in the OS keyring unless it cannot read one,
// and a keyring holds one account per user, so every provider would launch on
// the account this Mac is signed in to. The keyring itself is reached through
// the home directory — go-keyring reads the login keychain under $HOME/Library —
// so a home without it has no keyring, and agy falls back to the credential
// file in the provider's own gemini_dir. That is what makes one provider one
// account, and the file, not a keyring, is then the only place agy reads and
// writes the token: a refresh survives the session.
//
// It is macOS only: elsewhere the keyring is not in the home directory, and the
// launch keeps the SSH_CONNECTION switch instead, with the one thing that
// switch costs — a session agy believes is remote cannot read the clipboard.
// Here it costs nothing: agy behaves like the local session it is, so paste
// reads this Mac's clipboard and a sign-in calls back into the browser rather
// than asking for the code to be pasted back.
func AntigravityHome() (string, bool) {
	if runtime.GOOS != "darwin" {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, ".local", "share", "ak", "agy-home"), true
}

// AntigravityHomeKeychain is where a mirror would keep the login keychain if it
// did not leave it out; ak doctor reports a link that appeared there.
func AntigravityHomeKeychain(mirror string) string {
	return filepath.Join(mirror, AntigravityLibraryDir, AntigravityKeychainDir)
}

// MirrorAntigravityHome lays AntigravityHome out, or refreshes it: every entry
// of the real home linked through, and inside Library every entry but
// Keychains. A session reaches the files it always does — its configs, ssh keys
// and caches — while a keyring lookup finds nothing. Nothing is copied and no
// link is replaced, so a session's own files survive.
func MirrorAntigravityHome() error {
	mirror, ok := AntigravityHome()
	if !ok {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return err
	}
	if !isDir(filepath.Join(home, AntigravityLibraryDir, AntigravityKeychainDir)) {
		// No keychain to hide: either this home has none, or it is already a
		// mirror, as when ak runs inside one of these sessions.
		return nil
	}
	rel, err := filepath.Rel(home, mirror)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(mirror, 0o700); err != nil {
		return err
	}
	if err := mirrorChain(home, mirror, pathParts(rel)); err != nil {
		return err
	}
	// An ak that laid the mirror down before it took the chain apart left a
	// link from the mirror back to itself, which no later launch replaces: the
	// path a session would reach the mirror by must not exist.
	if self := filepath.Join(mirror, rel); isSymlink(self) {
		if err := os.Remove(self); err != nil {
			return err
		}
	}
	library := filepath.Join(home, AntigravityLibraryDir)
	dst := filepath.Join(mirror, AntigravityLibraryDir)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	return linkEntries(library, dst, AntigravityKeychainDir)
}

// mirrorChain links one level of the real home into the mirror at a time, down
// the path from the home to the mirror itself. Each step of that path is a
// directory of its own rather than a link: a linked ~/.local would lead a
// session back into the mirror through itself.
func mirrorChain(home, mirror string, chain []string) error {
	src, dst := home, mirror
	for i, name := range chain {
		// The home is linked through but for Library, which is laid out below.
		skip := []string{name}
		if i == 0 {
			skip = append(skip, AntigravityLibraryDir)
		}
		if err := linkEntries(src, dst, skip...); err != nil {
			return err
		}
		if i == len(chain)-1 {
			return nil
		}
		src = filepath.Join(src, name)
		dst = filepath.Join(dst, name)
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// linkEntries links every entry of src into dst but the named ones, which dst
// leaves out on purpose.
func linkEntries(src, dst string, skip ...string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if slices.Contains(skip, e.Name()) {
			continue
		}
		link := filepath.Join(dst, e.Name())
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(src, e.Name()), link); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// pathParts splits a relative path into the directory names it walks through.
func pathParts(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(rel, string(os.PathSeparator))
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}
