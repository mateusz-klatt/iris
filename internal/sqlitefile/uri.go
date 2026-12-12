// Package sqlitefile encodes filesystem paths for SQLite.
package sqlitefile

import (
	"net/url"
	"path/filepath"
	"strings"
)

// URI returns a file: URI without connection options. Use an absolute path for a
// disk file and a relative name for a file inside a rooted virtual filesystem.
func URI(path string) string {
	path = filepath.ToSlash(path)
	prefix := "file:"
	if strings.HasPrefix(path, "//") {
		// Keep the UNC server and share in the path with an empty URI authority.
		prefix = "file://"
	} else if len(path) >= 3 && path[1:3] == ":/" {
		// SQLite recognizes /C:/ as an absolute Windows drive path.
		prefix = "file:/"
	}
	return prefix + (&url.URL{Path: path}).EscapedPath()
}
