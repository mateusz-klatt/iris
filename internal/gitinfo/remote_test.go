package gitinfo

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
		// Iris reads the whole line, also the comment that Git leaves out.
		{"quoted with a comment", `"https://` + "fake-user:fake-pass" + `@forge/repo.git" # note`, ""},
		{"credentials in the comment", "git@forge:team/repo.git # was https://" + "fake-user:fake-pass" + "@forge/repo.git", ""},
		{"harmless comment", "git@forge:team/repo.git # see https://forge/team", "git@forge:team/repo.git # see https://forge/team"},
	} {
		for _, remote := range []string{"upstream", "origin"} {
			t.Run(tc.name+" in "+remote, func(t *testing.T) {
				dir := t.TempDir()
				writeFile(t, filepath.Join(dir, "config"), "[remote \""+remote+"\"]\nurl = "+tc.raw+"\n")
				if got := readRemote(dir); got != tc.want {
					t.Fatal("remote did not have the expected credential-free spelling")
				}
			})
		}
	}
}

// A clone says which folder it came from, however the folder was named to git (#986).
func TestACloneNamesItsFolder(t *testing.T) {
	// Git resolves the links of a working directory, and macOS has one above its temporary folders.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shop, app := filepath.Join(base, "shop #1"), filepath.Join(base, "app")
	for _, dir := range []string{shop, app} {
		gitIn(t, base, "init", "-q", dir)
	}
	for name, source := range map[string]string{
		"by its path":         shop,
		"with a slash behind": shop + string(filepath.Separator),
		"from beside it":      filepath.Join("..", "shop #1"),
	} {
		t.Run(name, func(t *testing.T) {
			clone := filepath.Join(t.TempDir(), "clone")
			gitIn(t, app, "clone", "-q", source, clone)
			repo, err := Find(clone)
			if err != nil {
				t.Fatal(err)
			}
			if want := FolderRemote + filepath.ToSlash(shop); repo.RemoteURL != want {
				t.Errorf("the clone has %q, want %q", repo.RemoteURL, want)
			}
		})
	}
}

// Any other remote is sent as it stands in git's config, and the hub looks for no folder then.
func TestARemoteThatIsNotTheFolderOfAClone(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"real", filepath.Join("real", "app"), "shop"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const host = "https://example.test/team/shop.git"
	written := func(path string) string { return strings.ReplaceAll(path, `\`, `\\`) }
	folder := written(filepath.Join(base, "shop"))
	gone := written(base + string(filepath.Separator) + filepath.Join("real", "app") + filepath.FromSlash("/../gone"))
	elsewhere := "D:/src/shop"
	if runtime.GOOS == "windows" {
		elsewhere = "/src/shop"
	}
	cases := map[string]struct{ config, want string }{
		// git remote add shop /src/shop is how one project takes over the history of another.
		"a folder under another name":           {"[remote \"shop\"]\nurl = " + folder + "\n", folder},
		"a folder that origin got as well":      {"[remote \"origin\"]\nurl = " + host + "\nurl = " + folder + "\n", folder},
		"an address that origin got as well":    {"[remote \"origin\"]\nurl = " + folder + "\nurl = " + host + "\n", host},
		"a path that is one on another system":  {"[remote \"origin\"]\nurl = " + elsewhere + "\n", elsewhere},
		"a way back to a folder that is gone":   {"[remote \"origin\"]\nurl = " + gone + "\n", gone},
		"a folder of origin and another remote": {"[remote \"shop\"]\nurl = " + folder + "\n[remote \"origin\"]\nurl = " + host + "\n", host},
	}
	if runtime.GOOS != "windows" {
		// Behind a link, the way back leads from where the link points to. Windows only crosses names out.
		if err := os.Symlink(filepath.Join(base, "real", "app"), filepath.Join(base, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(base, "real", "shop"), 0o700); err != nil {
			t.Fatal(err)
		}
		back := base + "/link/../shop"
		cases["a way back behind a link"] = struct{ config, want string }{"[remote \"origin\"]\nurl = " + back + "\n", back}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "config"), tc.config)
			if got := readRemote(dir); got != tc.want {
				t.Errorf("%q, want %q", got, tc.want)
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
		// Without a login name, a repository's own @ reads like a password's.
		"forge.example:repo@old.git":         "",
		"git@forge.example:repo@old.git":     "git@forge.example:repo@old.git",
		"ssh://forge.example/repo@old.git":   "ssh://forge.example/repo@old.git",
		"my.helper::git@forge.example:a.git": "",
		// The address of ext is a command, with or without an @.
		"ext::sh -c " + secret + " %S repo.git":       "",
		`"EXT::sshpass -p ` + secret + ` ssh" # note`: "",
		"hg::ext::curl --user " + secret + " forge":   "",
		"my-ext::https://forge/repo.git":              "my-ext::https://forge/repo.git",
		// Another URL behind the address or behind other text can hold a credential of its own.
		"my_helper::https://" + login + ":" + secret + "@forge/repo.git":     "",
		"my.helper::https://" + login + ":" + secret + "@forge/repo.git":     "",
		"my+helper::https://" + login + ":" + secret + "@forge/repo.git":     "",
		"my.helper/:https://" + login + ":" + secret + "@forge/repo":         "", // as an alias spells it
		"https://mirror/https://" + login + ":" + secret + "@forge/repo.git": "",
		"ssh://git@forge/a.git # was https://" + login + "@forge/a.git":      "",
		"/srv/repo.git # was https://" + login + "@forge/repo.git":           "",
		"my.helper::https://forge/repo.git":                                  "my.helper::https://forge/repo.git",
		"https://mirror/https://forge/repo.git":                              "https://mirror/https://forge/repo.git",
		// The other URL can be encoded, once or more, as a whole or in part.
		"https://mirror/https%3A%2F%2F" + login + "%3A" + secret + "%40forge%2Frepo.git":             "",
		"https://mirror/https%3a%2f%2f" + login + "%3a" + secret + "@forge/repo.git":                 "",
		"https://mirror/https://" + login + ":" + secret + "%40forge/repo.git":                       "",
		"https://mirror/https%253A%252F%252F" + login + "%253A" + secret + "%2540forge%252Frepo.git": "",
		"ssh://git@mirror/https:%2F/" + login + ":" + secret + "%40forge/100%":                       "",
		"https://mirror/https%3A%2F%2Fforge%2Frepo.git":                                              "https://mirror/https%3A%2F%2Fforge%2Frepo.git",
		"https://forge/%40scope/repo.git":                                                            "https://forge/%40scope/repo.git",
		"https://forge/a%3Ab%2F%40c/repo.git":                                                        "https://forge/a%3Ab%2F%40c/repo.git",
		// Git's HTTP client skips a third slash and logs in.
		"https:///" + login + ":" + secret + "@forge/repo.git":       "",
		"hg::HTTP:///" + login + ":" + secret + "@forge/repo.git":    "",
		"https://" + login + "@/" + login + ":" + secret + "@forge/": "",
		"https://" + login + "@/srv/repo.git":                        "https:///srv/repo.git",
		"https:///srv/repo.git":                                      "https:///srv/repo.git",
		"dropbox:///team/a@b/repo":                                   "dropbox:///team/a@b/repo",
		"FTPS:///" + login + ":" + secret + "@forge/repo.git":        "",
		"ftp:///" + secret + "@forge/repo.git":                       "",
		"http:///" + secret + "@forge/repo.git":                      "",
		"///srv/a@b/repo.git":                                        "///srv/a@b/repo.git",
		// The rest is judged like a remote that never had a userinfo.
		"https://" + login + "@forge/repo.git # ask a@corp": "",
	} {
		if got := StripRemoteCredentials(raw); got != want {
			t.Errorf("wrong spelling: got %q, want %q", got, want)
		}
		if got := StripRemoteCredentials(want); got != want {
			t.Errorf("%q changes when it is cleaned again: %q", want, got)
		}
	}
}

// Clients and the hub both clean, so a second pass must change nothing.
func TestStripRemoteCredentialsInCombination(t *testing.T) {
	const secret = "fake-pass"
	before := []string{"", " ", `"`, "'", "url=", "x:", "hg::", "a::b::", "hg:: ", "a:: b::", "my_helper::", "my.helper::", "my+helper::", "ext::", "Ext::sh -c "}
	address := []string{"https://fake-user:" + secret + "@forge.example", "HTTP://" + secret + "@forge", "ssh://git:" + secret + "@[::1]:22", "https://fake-user:" + secret + "/x@forge", "https://fake-user:" + secret + "?x@forge", "fake-user:" + secret + "@forge", "https:///fake-user:" + secret + "@forge", "https://mirror/https%3A%2F%2Ffake-user%3A" + secret + "%40forge", "https://mirror/https%253A%252F%252F" + secret + "%2540forge"}
	after := []string{"", "/", "/repo.git", "/repo@old.git", ":repo.git", "/repo.git ", `/repo.git" # note`, "/repo.git ; ask a@corp", "/repo.git # see https://forge/x@y"}
	for _, b := range before {
		for _, a := range address {
			for _, c := range after {
				raw := b + a + c
				clean := StripRemoteCredentials(raw)
				if strings.Contains(clean, secret) {
					t.Errorf("%q keeps its credential", raw)
				}
				if again := StripRemoteCredentials(clean); again != clean {
					t.Errorf("%q changes when it is cleaned again: %q", clean, again)
				}
			}
		}
	}
}

// A hook parses whatever the configuration holds. If each helper cost another pass over the
// rest, this would take longer than a test may run.
func TestStripRemoteCredentialsReadsManyHelpersInOnePass(t *testing.T) {
	raw := strings.Repeat("a::", 1<<20) + "@"
	if StripRemoteCredentials(raw) != raw {
		t.Error("an address without a credential changed")
	}
}
