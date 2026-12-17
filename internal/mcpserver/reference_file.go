package mcpserver

import (
	"io"
	"os"
	"path/filepath"
)

func readReferenceFile(path string) ([]byte, error) {
	file, err := openReferenceFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

func openReferenceFile(path string) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// On Windows, Root.Open lets another handle delete or rename the file.
	return root.Open(filepath.Base(path))
}

// renameReferenceFile publishes a temporary file created beside its destination.
func renameReferenceFile(temp, path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	// On Windows, Root.Rename can replace a destination that readers still hold open.
	return root.Rename(filepath.Base(temp), filepath.Base(path))
}
