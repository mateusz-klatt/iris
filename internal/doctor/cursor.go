package doctor

import (
	"errors"
	"os"
	"path/filepath"
)

// cursorCLIBody is the project permission file a headless cursor-agent reads.
// The allow list is exactly one tool. A trailing newline matches the other
// files doctor writes.
const cursorCLIBody = "{\"permissions\":{\"allow\":[\"Mcp(iris:whoami)\"],\"deny\":[]}}\n"

// cursorCLIAllow writes that file inside the scratch repository. writeSettings
// creates the directory at 0700 and the file at 0600, the same owner-only
// modes as the other files doctor creates. An existing path is left untouched:
// the caller must not start cursor-agent, and the file is never merged.
func cursorCLIAllow(repo string) error {
	path := filepath.Join(repo, ".cursor", "cli.json")
	if _, err := os.Lstat(path); err == nil {
		return errors.New(path + " already exists, so cursor-agent was not run and the file was left alone")
	}
	if err := writeSettings(path, []byte(cursorCLIBody)); err != nil {
		return errors.New("could not write " + path + ", so cursor-agent was not run: " + err.Error())
	}
	return nil
}
