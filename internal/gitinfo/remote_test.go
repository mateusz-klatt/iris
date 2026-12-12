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
