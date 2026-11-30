package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ReadRecordFile opens a configured record path. A .yaml or .json path names
// the same record across upgrades. Recheck YAML if it appeared during migration.
func ReadRecordFile(path string) ([]byte, error) {
	ext := filepath.Ext(path)
	if ext != ".yaml" && ext != ".json" {
		return os.ReadFile(path)
	}
	base := strings.TrimSuffix(path, ext)
	data, err := os.ReadFile(base + ".yaml")
	if !errors.Is(err, fs.ErrNotExist) {
		return data, err
	}
	if data, err = os.ReadFile(base + ".json"); !errors.Is(err, fs.ErrNotExist) {
		return data, err
	}
	return os.ReadFile(base + ".yaml")
}
