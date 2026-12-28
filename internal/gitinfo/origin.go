package gitinfo

import (
	"os"
	"path/filepath"
	"strings"
)

// originFolder is the folder on this computer that a checkout was cloned from, with slashes, or "" if its
// origin is anything else. Only origin says where a clone came from. Under another name a folder can be a
// second project, from which this one took something over, and the two would become one (#986). So can the
// folder of an origin with two addresses.
func originFolder(common string) string {
	addresses := configValues(common, `[remote "origin"]`, "url")
	if len(addresses) != 1 {
		return ""
	}
	address := addresses[0]
	// Two slashes and a login are a misspelled address, also where the system would take them for a path.
	if !filepath.IsAbs(address) || StripRemoteCredentials(address) != address {
		return ""
	}
	folder := filepath.Clean(address)
	if strings.Contains(address, "..") {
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
