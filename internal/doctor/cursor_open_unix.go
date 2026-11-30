//go:build unix

package doctor

import (
	"os"
	"syscall"
)

const cursorReadFlags = os.O_RDONLY | syscall.O_NONBLOCK
