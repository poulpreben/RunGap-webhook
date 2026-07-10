// Package storage archives the raw payloads (FIT + metadata) exactly as
// received, so they can always be re-parsed later as the pipeline improves.
package storage

import "context"

// Store persists an opaque blob under key and returns a location string
// (a filesystem path or an s3:// URI) describing where it landed. Get reads a
// blob back by the location string Put returned.
type Store interface {
	Put(ctx context.Context, key string, data []byte, contentType string) (location string, err error)
	Get(ctx context.Context, location string) ([]byte, error)
}
