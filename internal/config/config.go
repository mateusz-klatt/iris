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

// OwnerTokenName is the file in the configuration directory that keeps the owner's token of a hub
// whose own computer has a token of its own in hub.token (ADR 040).
const OwnerTokenName = "owner.token"

// Default is the hub's configuration without flags. TokenFile is the owner's: owner.token if it is
// there, otherwise hub.token, which the hub and its computer then share.
func Default() (Config, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return Config{}, err
	}
	dir = filepath.Join(dir, "iris")
	owner := filepath.Join(dir, OwnerTokenName)
	if _, err = os.Lstat(owner); err != nil {
		owner = filepath.Join(dir, "hub.token")
	}
	return Config{Listen: "127.0.0.1:7878", Database: filepath.Join(dir, "hub.db"), TokenFile: owner}, nil
}

// SaveToken replaces filename with token, readable by its owner only. If it fails, the old file stays.
func SaveToken(filename, token string) error { return saveToken(filename, token, true) }

// CheckTokenFile reports why SaveToken could not replace filename. It is for a caller that can get the
// token only once: it does all that SaveToken does, except for giving the new file its place.
func CheckTokenFile(filename string) error { return saveToken(filename, "", false) }

func saveToken(filename, token string, replace bool) error {
	if info, err := os.Lstat(filename); err == nil && !info.Mode().IsRegular() {
		return errors.New("token must be a regular file")
	}
	dir := filepath.Dir(filename)
	err := os.MkdirAll(dir, 0700)
	var f *os.File
	if err == nil {
		f, err = os.CreateTemp(dir, ".token-*")
	}
	if err != nil {
		return err
	}
	if err = OwnerOnly(f.Name()); err == nil {
		_, err = f.WriteString(token + "\n")
	}
	if err == nil {
		err = syncTokenFile(f)
	}
	if err = errors.Join(err, f.Close()); err == nil && replace {
		err = os.Rename(f.Name(), filename)
	}
	if err != nil || !replace {
		_ = os.Remove(f.Name())
	}
	return err
}

// ErrListen is the only text a refused listen address produces. It does not quote
// the value: a hub URL pasted as the address, perhaps by an older install, can carry
// a user name and password.
var ErrListen = errors.New("listen address must be host:port")

// CheckListen accepts host:port and nothing else. The host is empty (every
// address), a hostname or IPv4 address, or a bracketed IP address. net.Listen
// accepts a bracketed IPv4 address such as [127.0.0.1], so it is kept. Hostname
// labels may contain ASCII letters, digits, underscores and hyphens, so container
// service names such as iris_hub work. A zone may also contain dots. The port is
// decimal, 0 to 65535, or empty, which like 0 asks the system for a free port,
// or a service name such as http-alt, which net.Listen looks up in the local
// services database, ignoring case: ASCII letters, digits and hyphens, with at
// least one letter. Refusals use a fixed error before lookup or bind.
func CheckListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ErrListen
	}
	if port == "" {
		port = "0"
	}
	_, decimal := strconv.ParseUint(port, 10, 16)
	named := strings.Trim(port, serviceChars) == "" && strings.ContainsAny(port, letters)
	if decimal != nil && !named || !listenHost(host, strings.HasPrefix(listen, "[")) {
		return ErrListen
	}
	return nil
}

const (
	letters      = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	serviceChars = letters + digits + "-"
	digits       = "0123456789"
	nameChars    = letters + digits + "-_"
	zoneChars    = nameChars + "."
)

func listenHost(host string, bracketed bool) bool {
	if bracketed {
		addr, err := netip.ParseAddr(host)
		return err == nil && (addr.Is4() || addr.Is6() && strings.Trim(addr.Zone(), zoneChars) == "")
	}
	if host == "" {
		return true
	}
	if strings.Trim(host, digits+".") == "" {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is4()
	}
	name := strings.TrimSuffix(host, ".")
	if len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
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
