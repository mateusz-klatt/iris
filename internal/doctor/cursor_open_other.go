//go:build !unix

package doctor

import "os"

const cursorReadFlags = os.O_RDONLY
