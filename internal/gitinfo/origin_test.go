package gitinfo

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
			if want := filepath.ToSlash(shop); repo.OriginFolder != want {
				t.Errorf("the clone names the folder %q, want %q", repo.OriginFolder, want)
			}
		})
	}
	if repo, err := Find(shop); err != nil || repo.OriginFolder != "" {
		t.Errorf("a checkout without a remote names the folder %q, %v", repo.OriginFolder, err)
	}
}

func TestOnlyTheFolderOfAnOriginIsNamed(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"real", filepath.Join("real", "app"), "shop"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	written := func(path string) string { return strings.ReplaceAll(path, `\`, `\\`) }
	folder, other := written(filepath.Join(base, "shop")), written(filepath.Join(base, "real"))
	elsewhere := "D:/src/shop"
	if runtime.GOOS == "windows" {
		elsewhere = "/src/shop"
	}
	const host = "https://example.test/team/shop.git"
	origin := func(addresses ...string) string {
		return "[remote \"origin\"]\nurl = " + strings.Join(addresses, "\nurl = ") + "\n"
	}
	shop := filepath.ToSlash(filepath.Join(base, "shop"))
	cases := map[string]struct{ config, want string }{
		"a folder":                                     {origin(folder), shop},
		"a folder in a section with a capital":         {"[Remote \"origin\"]\nurl = " + folder + "\n", shop},
		"a folder in quotes":                           {origin(`"` + folder + ` #1"`), shop + " #1"},
		"a folder and a comment behind it":             {origin(folder + " #1"), ""},
		"a folder and other keys of other sections":    {"[url]\nurl = " + other + "\n[branch \"origin\"]\nurl = " + other + "\n" + origin(folder), shop},
		"a folder with a backslash at its end":         {origin(folder + `\\`), filepath.ToSlash(filepath.Clean(filepath.Join(base, "shop") + `\`))},
		"a folder with two dots in its name":           {origin(folder + "..old"), shop + "..old"},
		"a way back":                                   {origin(other + written(filepath.FromSlash("/app/../../shop"))), shop},
		"a way back to a folder that is gone":          {origin(other + written(filepath.FromSlash("/app/../gone"))), ""},
		"a host":                                       {origin(host), ""},
		"a folder relative to the checkout":            {origin("../shop"), ""},
		"a path that is one on another system":         {origin(elsewhere), ""},
		"a misspelled address with a login":            {origin("//" + "fake-user:fake-pass" + "@forge/shop.git"), ""},
		"a folder and a host":                          {origin(folder, host), ""},
		"a host and a folder":                          {origin(host, folder), ""},
		"two folders":                                  {origin(folder, folder), ""},
		"two folders, one behind the header":           {origin(folder) + "[remote \"origin\"] url = " + other + "\n", ""},
		"two folders, one in an older section":         {origin(folder) + "[Remote.Origin]\nurl = " + other + "\n", ""},
		"a folder whose name goes on in the next line": {origin(folder+`\`) + "op\n", ""},
		"an address without a value":                   {"[remote \"origin\"]\nurl\n", ""},
		"a folder under another name":                  {"[remote \"shop\"]\nurl = " + folder + "\n", ""},
		"a folder of another remote and a host":        {"[remote \"shop\"]\nurl = " + folder + "\n" + origin(host), ""},
		// To git, Origin is a second remote beside origin. The hub gets its address here.
		"a folder and one under a name in capitals": {origin(folder) + "[remote \"Origin\"]\nurl = " + other + "\n", ""},
		"a folder under a name in capitals":         {"[remote \"Origin\"]\nurl = " + folder + "\n", ""},
		"another key of origin":                     {"[remote \"origin\"]\npushurl = " + folder + "\n", ""},
		"the next remote, with a comment":           {"[remote \"origin\"]\nfetch = x\n[remote \"shop\"] # not origin\nurl = " + folder + "\n", ""},
	}
	if runtime.GOOS != "windows" {
		// Behind a link, the way back leads from where the link points to. Windows only crosses names out.
		if err := os.Symlink(filepath.Join(base, "real", "app"), filepath.Join(base, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(base, "real", "shop"), 0o700); err != nil {
			t.Fatal(err)
		}
		cases["a way back behind a link"] = struct{ config, want string }{origin(base + "/link/../shop"), ""}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "config"), tc.config)
			if got := originFolder(dir, readRemote(dir)); got != tc.want {
				t.Errorf("names the folder %q, want %q", got, tc.want)
			}
		})
	}
	if got := originFolder(t.TempDir(), ""); got != "" {
		t.Errorf("without a config file: %q", got)
	}
}
