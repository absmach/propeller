package cli

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	cmdListUse   = "list"
	cmdViewUse   = "view <id>"
	cmdDeleteUse = "delete <id>"
	cmdStartUse  = "start <id>"
	cmdStopUse   = "stop <id>"
	cmdCreateUse = "create"
)

// writeConfigFile writes content to path, first clearing any directory that
// Docker Compose may have auto-created at that path (bind mounts do this when
// the source file does not yet exist). A non-empty directory is left alone.
func writeConfigFile(path string, content []byte) error {
	info, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to stat %s: %w", path, err)
	}

	if err == nil && info.IsDir() {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("%s is a directory and could not be cleared: %w", path, err)
		}
	}

	// Never truncate the only copy of a journal or publish a partial key.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".propeller-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(content); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()

	return dir.Sync()
}
