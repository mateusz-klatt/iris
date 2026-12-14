package sqlitefile

import (
	"path/filepath"
	"testing"
)

func TestURI(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/var/db/iris # %20.db", "file:/var/db/iris%20%23%20%2520.db"},
		{"iris.db?restored", "file:iris.db%3Frestored"},
		{"C:/Iris Data/iris # %.db", "file:/C:/Iris%20Data/iris%20%23%20%25.db"},
		{"//server/share/Iris Data/iris # %.db", "file:////server/share/Iris%20Data/iris%20%23%20%25.db"},
	} {
		if got := URI(filepath.FromSlash(tc.path)); got != tc.want {
			t.Errorf("URI(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}
