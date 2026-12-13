package gitinfo

import (
	"path/filepath"
	"testing"
)

func TestReadRemoteOmitsCredentials(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"https password", "https://" + "fake-user:fake-pass" + "@forge/repo.git", "https://forge/repo.git"},
		{"https spelling", "HTTPS://" + "fake-user:fake-pass" + "@Forge:443/a%2fb.git", "HTTPS://Forge:443/a%2fb.git"},
		{"http token", "http://" + "fake-user" + "@forge/repo.git", "http://forge/repo.git"},
		{"ssh password", "ssh://" + "git:fake-pass" + "@forge/repo.git", "ssh://git@forge/repo.git"},
		{"ssh user", "ssh://git@forge/repo.git", "ssh://git@forge/repo.git"},
		{"scp", "git@forge:repo.git", "git@forge:repo.git"},
		{"malformed authority", "https://" + "fake-user:fake%pass" + "@forge/repo.git", ""},
		{"malformed http token", "https://" + "fake-user" + "@[forge/repo.git", ""},
		{"opaque", "https:" + "fake-user:fake-pass" + "@forge/repo.git", ""},
		{"schemeless credentials", "fake-user:fake-pass" + "@forge", ""},
		{"relative path", "../repo.git", "../repo.git"},
		{"at sign in URL path", "https://forge/at@sign.git", "https://forge/at@sign.git"},
		{"scheme relative", "//" + "fake-user:fake-pass" + "@forge/repo.git", "//forge/repo.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "config"), "[remote \"upstream\"]\nurl = "+tc.raw+"\n")
			if got := readRemote(dir); got != tc.want {
				t.Fatal("remote did not have the expected credential-free spelling")
			}
		})
	}
}

func TestStripRemoteCredentials(t *testing.T) {
	// The parts are joined here so that no test value looks like a real credential in a URL.
	const login, secret = "fake-user", "fake-pass"
	for raw, want := range map[string]string{
		// The address is kept as it is spelled.
		"file:///home/a@corp/repo.git":          "file:///home/a@corp/repo.git",
		`C:\Users\a@corp\repo.git`:              `C:\Users\a@corp\repo.git`,
		"C:/Users/a@corp/repo.git":              "C:/Users/a@corp/repo.git",
		`\\server\a@corp\repo.git`:              `\\server\a@corp\repo.git`,
		"/home/a@corp/repo.git":                 "/home/a@corp/repo.git",
		"../a@corp:old/repo.git":                "../a@corp:old/repo.git",
		"repo@old":                              "repo@old",
		"github.com:org/@team/repo.git":         "github.com:org/@team/repo.git",
		"git@github.com:org/@team/repo.git":     "git@github.com:org/@team/repo.git",
		"git@github.com:repo@old.git":           "git@github.com:repo@old.git",
		"https://forge:8443/a@b/repo.git?ref=1": "https://forge:8443/a@b/repo.git?ref=1",
		"ssh://git@[::1]:22/a@b/repo.git":       "ssh://git@[::1]:22/a@b/repo.git",
		"ssh://[::1]/a@b/repo.git":              "ssh://[::1]/a@b/repo.git",
		// Userinfo is removed. Only SSH keeps a login name.
		"ftp://" + login + "@forge/repo.git":                       "ftp://forge/repo.git",
		"git://" + login + ":" + secret + "@forge/repo.git":        "git://forge/repo.git",
		"git+ssh://git:" + secret + "@forge/repo.git":              "git+ssh://git@forge/repo.git",
		"ssh://:" + secret + "@forge/repo.git":                     "ssh://forge/repo.git",
		"https://" + login + ":" + secret + "@more@forge/repo.git": "https://forge/repo.git",
		"codecommit::eu-west-1://" + login + "@repo":               "codecommit::eu-west-1://repo",
		" https://" + login + "@forge/repo.git ":                   "https://forge/repo.git",
		// A credential that cannot be told from the address makes the remote unusable.
		"a@corp.com:" + secret + "@github.com:org/repo.git": "",
		"https://" + login + "#x@forge/repo.git":            "",
		"https://" + login + ":a?b@forge/repo.git":          "",
		"https://" + login + ":a/b@forge/repo.git":          "",
		"ext::" + login + ":" + secret + "@forge":           "",
	} {
		if got := StripRemoteCredentials(raw); got != want {
			t.Errorf("wrong spelling: got %q, want %q", got, want)
		}
		if got := StripRemoteCredentials(want); got != want {
			t.Errorf("%q changes when it is cleaned again: %q", want, got)
		}
	}
}
