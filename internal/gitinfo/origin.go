package gitinfo

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// originFolder is the folder on this computer that a checkout was cloned from, with slashes, or "" if its
// origin is anything else. Only origin says where a clone came from. Under another name a folder can be a
// second project, from which this one took something over, and the two would become one (#986). So can the
// folder of an origin with two addresses.
//
// remote is the address that the hub gets, and it has to be the one that git reads. It isn't if a login was
// removed from it, if a comment is behind it, if it goes on in the next line, or if it is that of a remote
// called Origin.
func originFolder(common, remote string) string {
	addresses := configValues(common, "remote", `"origin"`, "url")
	addresses = append(addresses, configValues(common, "remote.origin", "", "url")...) // the older way to write it
	if len(addresses) != 1 {
		return ""
	}
	address := configString(addresses[0])
	if address != configString(`"`+remote+`"`) || !filepath.IsAbs(address) {
		return ""
	}
	folder := filepath.Clean(address)
	if slices.Contains(strings.Split(filepath.ToSlash(address), "/"), "..") {
		// git clone ../shop leaves /src/app/../shop. Clean only crosses names out, and that is another folder
		// if app is a link. So the disk has to agree.
		named, _ := os.Stat(address)
		cleaned, _ := os.Stat(folder)
		if !os.SameFile(named, cleaned) {
			return ""
		}
	}
	return filepath.ToSlash(folder)
}
