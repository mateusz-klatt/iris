package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestTLSRequiredOutsideLiteralLoopback(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:7878", "[::1]:7878"} {
		if err := (Config{Listen: addr}).Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, addr := range []string{"0.0.0.0:7878", ":7878", "localhost:7878", "192.0.2.1:7878"} {
		c := Config{Listen: addr}
		if c.Validate() == nil {
			t.Fatal(addr)
		}
		c.TLSCert = "cert"
		c.TLSKey = "key"
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if (Config{Listen: "127.0.0.1:7878", TLSCert: "cert"}).Validate() == nil {
		t.Fatal("incomplete TLS accepted")
	}
}

// A listen value that is not exactly host:port is refused with fixed text, so
// credentials pasted into it never reach an error, a log or a listener.
func TestListenRefusalDoesNotQuoteTheValue(t *testing.T) {
	const secret = "s3cret"
	for _, listen := range []string{
		"user:" + secret + "@127.0.0.1:7878",
		"u" + secret + "@127.0.0.1:7878",
		"http://127.0.0.1:7878",
		"127.0.0.1:7878/" + secret,
		"127.0.0.1:7878?" + secret,
		"127.0.0.1:7878#" + secret,
		"127.0.0.1 " + secret + ":7878",
		"127.0.0.1",
		// A port is decimal and in range, or a plain service name; net.Listen would
		// quote anything else.
		"127.0.0.1:7878%40user:" + secret,
		"127.0.0.1:" + secret + "@hub",
		"127.0.0.1:65536",
		"127.0.0.1:123456",
		"127.0.0.1:+80",
		"127.0.0.1:-1",
		"127.0.0.1:6_553",
		"127.0.0.1:http_alt",
		"127.0.0.1:http.alt",
		"127.0.0.1:--",
		"iris_hub:" + secret + "%40",
		// Brackets hold an IP address. Only IPv6 may add an interface zone.
		"[" + secret + "]:7878",
		"[127.0.0.1%" + secret + "]:7878",
		"[localhost]:7878",
		"[]:7878",
		"[fe80::1%" + secret + "@x]:7878",
		"[fe80::1%eth0 " + secret + "]:7878",
		"[fe80::1%eth0%other]:7878",
		"[fe80::1%]:7878",
		// A host is a DNS name or IPv4 address, with no other text.
		"256.0.0.1:7878",
		"::1:7878",
		"127.0.0.1%40" + secret + ":7878",
		"host\v" + secret + ":7878",
		"host " + secret + ":7878",
		"-" + secret + ".example:7878",
		secret + "-.example:7878",
		secret + "..example:7878",
		strings.Repeat("a", 64) + ".example:7878",
		strings.Repeat("a.", 127) + "ab:7878",
	} {
		for _, c := range []Config{{Listen: listen}, {Listen: listen, TLSCert: "cert", TLSKey: "key"}} {
			err := c.Validate()
			if !errors.Is(err, ErrListen) || err.Error() != ErrListen.Error() || strings.Contains(err.Error(), secret) {
				t.Fatalf("%q: %v", listen, err)
			}
		}
	}
	for _, listen := range []string{
		"127.0.0.1:7878", "[::1]:0", ":443", ":0", "0.0.0.0:7878", "[::]:7878", "127.0.0.1:65535",
		"[fe80::1%eth0]:7878", "[fe80::1%12]:7878", "hub-1.example.internal:443", "localhost:7878",
		"[fe80::1%veth_0.1-2]:7878", "hub.example.:443", "127.0.0.1:00007878",
		strings.Repeat("a", 63) + ".example:7878",
		// An empty port asks for a free one, as 0 does and as net.Listen allows.
		"127.0.0.1:", ":", "[::1]:",
		// Docker Compose service names may contain underscores.
		"iris_hub:7878", "_iris.example:7878", "stack_iris_hub_1.internal:443",
		// net.Listen accepts a bracketed IPv4 literal, and earlier releases did too.
		"[127.0.0.1]:7878", "[0.0.0.0]:",
		// A service name binds as it did before host:port was checked.
		"127.0.0.1:http-alt", ":http", "[::1]:https",
		// Go looks a service name up ignoring case.
		"127.0.0.1:HTTP", ":Http-Alt",
	} {
		if err := CheckListen(listen); err != nil {
			t.Fatalf("%q: %v", listen, err)
		}
	}
	// A bracketed loopback literal is still loopback, so it needs no TLS.
	if err := (Config{Listen: "[127.0.0.1]:7878"}).Validate(); err != nil {
		t.Fatal(err)
	}
}
func TestOwnerOnlyStableToken(t *testing.T) {
	p := filepath.Join(t.TempDir(), "token")
	a, err := Token(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Token(p)
	if err != nil || a != b {
		t.Fatalf("unstable token: %v", err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	if err = os.WriteFile(p, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Token(p); err == nil {
		t.Fatal("short token accepted")
	}
}
func TestTokenSymlinkRejected(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("do not overwrite"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		// ERROR_PRIVILEGE_NOT_HELD: this Windows account cannot create the test input.
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("symlink creation requires Developer Mode or SeCreateSymbolicLinkPrivilege")
		}
		t.Fatal(err)
	}
	if token, err := Token(link); token != "" || err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("symlink accepted or refused for the wrong reason: %q %v", token, err)
	}
	if raw, err := os.ReadFile(target); err != nil || string(raw) != "do not overwrite" {
		t.Fatalf("symlink target changed: %q %v", raw, err)
	}
}

func TestDefaultUsesTheConfigDirAndRejectsABadListen(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:7878" || cfg.Database != filepath.Join(dir, "iris", "hub.db") || cfg.TokenFile != filepath.Join(dir, "iris", "hub.token") {
		t.Fatalf("%+v", cfg)
	}
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("AppData", "")
	if _, err = Default(); err == nil {
		t.Fatal("missing config dir")
	}
	if err = (Config{Listen: "not-an-address"}).Validate(); err == nil {
		t.Fatal("bad listen")
	}
}

func TestTokenRejectsADirectoryAndABlockedParent(t *testing.T) {
	dir := t.TempDir()
	if _, err := Token(dir); err == nil {
		t.Fatal("directory accepted")
	}
	parent := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(parent, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Token(filepath.Join(parent, "hub.token")); err == nil {
		t.Fatal("created a token under a file")
	}
	if err := secureToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing token")
	}
}

func TestTokenRemovesAPartialFileWhenCreationFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.token")

	origEntropy, origSync, origLstat, origRead := readEntropy, syncTokenFile, lstatToken, readTokenFile
	t.Cleanup(func() {
		readEntropy, syncTokenFile, lstatToken, readTokenFile = origEntropy, origSync, origLstat, origRead
	})

	readEntropy = func([]byte) (int, error) { return 0, errors.New("no entropy") }
	if _, err := Token(path); err == nil || !strings.Contains(err.Error(), "no entropy") {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial token left behind", err)
	}
	readEntropy = origEntropy

	syncTokenFile = func(*os.File) error { return errors.New("sync failed") }
	if _, err := Token(path); err == nil || !strings.Contains(err.Error(), "sync failed") {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial token left behind", err)
	}
	syncTokenFile = origSync

	if _, err := Token(path); err != nil {
		t.Fatal(err)
	}
	lstatToken = func(string) (os.FileInfo, error) { return nil, errors.New("gone") }
	if _, err := Token(path); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatal(err)
	}
	lstatToken = origLstat
	readTokenFile = func(string) ([]byte, error) { return nil, errors.New("unreadable") }
	if _, err := Token(path); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatal(err)
	}
}
