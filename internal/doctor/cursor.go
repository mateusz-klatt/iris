package doctor

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/mateusz-klatt/iris/internal/config"
)

// cursorCLIBody is the project permission file a headless cursor-agent reads.
// The allow list is exactly one tool. A trailing newline matches the other
// files doctor writes.
const cursorCLIBody = "{\"permissions\":{\"allow\":[\"Mcp(iris:whoami)\"],\"deny\":[]}}\n"

// cursorDataDir is where this run's MCP approval is stored. cursor-agent
// writes it under CURSOR_DATA_DIR, which doctor sets to this directory inside
// the scratch repository. It is not the user's ~/.cursor.
const cursorDataDir = ".cursor-data"

// cursorOwnerOnly applies the token directory's owner-only DACL on Windows
// before anything is created inside it, so a new file inherits that DACL.
// Mode 0700 does not mean owner-only there. On Unix this is a no-op and the
// mode bits are the protection. Tests replace it.
var cursorOwnerOnly = config.OwnerOnly

// cursorMkdir creates one directory inside the root. Tests replace it to
// refuse a name the filesystem would otherwise accept.
var cursorMkdir = func(root *os.Root, name string) error {
	return root.Mkdir(name, 0o700)
}

// cursorIrisPath is the iris binary the scratch MCP server runs. A live run
// must not use the iris named in the user's global mcp.json: that entry has
// no env, and cursor-agent does not pass the parent environment to a stdio
// server. Tests replace it.
var cursorIrisPath = os.Executable

// cursorWriteBody writes one exclusive file. Tests replace it to fail a write
// after the file has been created.
var cursorWriteBody = func(f *os.File, body []byte) error {
	_, err := f.Write(body)
	return err
}

// cursorMarshalString encodes one JSON string. Tests replace it.
var cursorMarshalString = func(s string) ([]byte, error) { return json.Marshal(s) }

// cursorCLIAllow writes the permission file inside the scratch repository.
// An existing path is left untouched: the caller must not start cursor-agent,
// and the file is never merged.
func cursorCLIAllow(repo string) error {
	return writeCursorTree(repo, []string{".cursor"}, []cursorScratchFile{{
		name: filepath.Join(".cursor", "cli.json"),
		body: []byte(cursorCLIBody),
	}})
}

// cursorLiveFiles writes the permission file and a project MCP server that
// names the scratch hub. cursor-agent 2026.11.22 keeps a short environment
// for a stdio server (HOME, PATH, and the like) and does not copy
// IRIS_HUB_URL or IRIS_TOKEN_FILE from its parent. A project .cursor/mcp.json
// entry named iris replaces the global entry of the same name, and its env
// object is the environment the server actually receives. The server is not
// loaded until `cursor-agent mcp enable iris` records an approval under
// CURSOR_DATA_DIR; that command is separate, and this function only writes
// the files. An existing path is left untouched and nothing else is written.
func cursorLiveFiles(repo, command, hubURL, tokenFile string) error {
	body, err := cursorMCPBody(command, hubURL, tokenFile)
	if err != nil {
		return cursorWriteErr(filepath.Join(repo, ".cursor", "mcp.json"), err)
	}
	return writeCursorTree(repo, []string{".cursor", cursorDataDir}, []cursorScratchFile{
		{name: filepath.Join(".cursor", "cli.json"), body: []byte(cursorCLIBody)},
		{name: filepath.Join(".cursor", "mcp.json"), body: body},
	})
}

type cursorScratchFile struct {
	name string
	body []byte
}

func cursorMCPBody(command, hubURL, tokenFile string) ([]byte, error) {
	quoted := make([]string, 3)
	for i, part := range []string{command, hubURL, tokenFile} {
		b, err := cursorMarshalString(part)
		if err != nil {
			return nil, err
		}
		quoted[i] = string(b)
	}
	return []byte(`{"mcpServers":{"iris":{"command":` + quoted[0] + `,"args":["mcp","--client","cursor"],"env":{"IRIS_HUB_URL":` + quoted[1] + `,"IRIS_TOKEN_FILE":` + quoted[2] + "}}}}\n"), nil
}

// writeCursorTree creates each directory with os.Root, so a symlink cannot
// redirect the write out of the scratch repository, then creates each file
// with O_EXCL. A separate existence check and a truncating write would let a
// file appear in between and be emptied. An existing file is not opened.
func writeCursorTree(repo string, dirs []string, files []cursorScratchFile) error {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return cursorWriteErr(filepath.Join(repo, ".cursor", "cli.json"), err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range dirs {
		if err := ensureRealDir(root, repo, name); err != nil {
			return err
		}
	}
	for _, file := range files {
		if _, err := root.Lstat(file.name); err == nil {
			return cursorExistsErr(filepath.Join(repo, file.name))
		}
	}
	for _, name := range dirs {
		if err := cursorOwnerOnly(filepath.Join(repo, name)); err != nil {
			return cursorWriteErr(filepath.Join(repo, name), err)
		}
	}
	var created []string
	for _, file := range files {
		if err := writeExclusive(root, file.name, file.body); err != nil {
			for _, name := range created {
				_ = root.Remove(name)
			}
			return cursorWriteErr(filepath.Join(repo, file.name), err)
		}
		created = append(created, file.name)
	}
	return nil
}

// ensureRealDir creates name inside the root. A symlink is refused, including
// one whose target stays inside the root: os.Root follows those, and the
// scratch repository must not gain a directory by following a link.
func ensureRealDir(root *os.Root, repo, name string) error {
	info, err := root.Lstat(name)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New(filepath.Join(repo, name) + " is a symlink, so cursor-agent was not run and the link was left alone")
	}
	if err == nil && !info.IsDir() {
		target := filepath.Join(repo, name)
		if name == ".cursor" {
			target = filepath.Join(repo, ".cursor", "cli.json")
		}
		return cursorWriteErr(target, errors.New(name+" is not a directory"))
	}
	if err != nil {
		if mkErr := cursorMkdir(root, name); mkErr != nil {
			target := filepath.Join(repo, ".cursor", "cli.json")
			if name != ".cursor" {
				target = filepath.Join(repo, name)
			}
			return cursorWriteErr(target, mkErr)
		}
	}
	return nil
}

func writeExclusive(root *os.Root, name string, body []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = cursorWriteBody(f, body)
	_ = f.Close()
	if err != nil {
		_ = root.Remove(name)
		return err
	}
	return nil
}

func cursorExistsErr(path string) error {
	return errors.New(path + " already exists, so cursor-agent was not run and the file was left alone")
}

func cursorWriteErr(path string, err error) error {
	return errors.New("could not write " + path + ", so cursor-agent was not run: " + err.Error())
}
