package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Disk stores blobs on the local filesystem rooted at Dir.
type Disk struct {
	Dir string
}

func NewDisk(dir string) (*Disk, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create storage dir: %w", err)
	}
	return &Disk{Dir: dir}, nil
}

func (d *Disk) Put(_ context.Context, key string, data []byte, _ string) (string, error) {
	path := filepath.Join(d.Dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("mkdir: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// Get reads back a blob by the absolute path Put returned. Rows written by
// the S3 backend before a migration to disk storage carry s3:// URIs; their
// keys are resolved against Dir so backfills keep working after the switch.
func (d *Disk) Get(_ context.Context, location string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(location, "s3://"); ok {
		if _, key, ok := strings.Cut(rest, "/"); ok {
			location = filepath.Join(d.Dir, filepath.FromSlash(key))
		}
	}
	return os.ReadFile(location)
}
