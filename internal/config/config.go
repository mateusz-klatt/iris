// Package config holds local hub configuration and credential file handling.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Failure points a test can replace. Production uses the real calls.
var (
	readEntropy   = rand.Read
	syncTokenFile = func(f *os.File) error { return f.Sync() }
	lstatToken    = os.Lstat
	readTokenFile = os.ReadFile
)

type Config struct {
	Listen, Database, TokenFile, TLSCert, TLSKey string
	AllowedHosts                                 []string
}

func Default() (Config, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return Config{}, err
	}
	dir = filepath.Join(dir, "iris")
	return Config{Listen: "127.0.0.1:7878", Database: filepath.Join(dir, "hub.db"), TokenFile: filepath.Join(dir, "hub.token")}, nil
}

// ErrListen is the only text a refused listen address produces. It does not quote
// the value: a hub URL pasted as the address, perhaps by an older install, can carry
// a user name and password.
var ErrListen = errors.New("listen address must be host:port")

// CheckListen accepts host:port and nothing else. The host is empty (every
// address), a DNS name or IPv4 address, or a bracketed IPv6 address whose zone,
// if any, is an interface name or index. The port is decimal, 0 to 65535. Any
// other text, such as a user name, password, scheme, path or space, is refused,
// so no later error, such as a failed lookup or bind, can quote it.
func CheckListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || !listenPort(port) || !listenHost(host, strings.HasPrefix(listen, "[")) {
		return ErrListen
	}
	return nil
}

func listenPort(port string) bool {
	if port == "" || len(port) > 5 || strings.Trim(port, digits) != "" {
		return false
	}
	n, _ := strconv.Atoi(port)
	return n <= 65535
}

const (
	digits    = "0123456789"
	nameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ" + digits + "-"
	zoneChars = nameChars + "._"
)

func listenHost(host string, bracketed bool) bool {
	if bracketed {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6() && strings.Trim(addr.Zone(), zoneChars) == ""
	}
	if host == "" {
		return true
	}
	if len(host) > 253 {
		return false
	}
	// A DNS name. An IPv4 address is one too, as far as its characters go.
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || strings.Trim(label, nameChars) != "" {
			return false
		}
	}
	return true
}

func (c Config) Validate() error {
	if err := CheckListen(c.Listen); err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(c.Listen)
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New("both TLS certificate and key are required")
	}
	if host != "127.0.0.1" && host != "::1" && c.TLSCert == "" {
		return errors.New("a non-loopback listen address requires TLS")
	}
	return nil
}
func Token(filename string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if err = secureToken(filename); err != nil {
			_ = f.Close()
			_ = os.Remove(filename)
			return "", err
		}
		var b [32]byte
		if _, err = readEntropy(b[:]); err != nil {
			_ = f.Close()
			_ = os.Remove(filename)
			return "", err
		}
		token := base64.RawURLEncoding.EncodeToString(b[:])
		_, err = f.WriteString(token + "\n")
		if err == nil {
			err = syncTokenFile(f)
		}
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(filename)
			return "", err
		}
		return token, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := lstatToken(filename)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("token must be a regular file")
	}
	if err = secureToken(filename); err != nil {
		return "", err
	}
	raw, err := readTokenFile(filename)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) < 32 {
		return "", fmt.Errorf("invalid token file")
	}
	return token, nil
}
