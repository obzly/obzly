package screenshots

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"obzly/internal/config"
	"obzly/internal/storage/segments"
)

// keyPrefix is outside the signal streams' prefixes, which are all `obzly reconcile` lists.
const keyPrefix = "synthetic-screenshots"

// passedFolder, below the project's, holds pictures of runs that didn't fail. The path says so rather
// than a column: the sweep of releases before v1.3.7 can't read a wider table, so a rollback would stop it.
const passedFolder = "passed"

// store writes pictures to the bucket, or below directory without one.
type store struct {
	bucketURL string
	directory string

	mu     sync.Mutex
	bucket *segments.ObjectStore
}

func newStore() *store {
	env := config.GetEnv()
	return &store{bucketURL: env.ObjectStorageURL, directory: env.LogsDataDir}
}

func (s *store) inBucket() bool { return s.bucketURL != "" }

func (s *store) put(ctx context.Context, path string, picture []byte) error {
	if !s.inBucket() {
		target := s.file(path)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, picture, 0o600)
	}
	bucket, err := s.open(ctx)
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp("", "obzly-screenshot-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	_, err = temporary.Write(picture)
	if err := errors.Join(err, temporary.Close()); err != nil {
		return err
	}
	return bucket.Upload(ctx, path, temporary.Name())
}

// get reads a picture; errMissing when it is gone.
func (s *store) get(ctx context.Context, shot screenshot) ([]byte, error) {
	if !shot.InBucket {
		picture, err := os.ReadFile(s.file(shot.Path))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return picture, err
	}
	bucket, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	picture, err := bucket.ReadRange(ctx, shot.Path, 0, -1)
	if segments.IsNotFound(err) {
		return nil, ErrNotFound
	}
	return picture, err
}

// remove deletes a picture; one already gone is fine.
func (s *store) remove(ctx context.Context, shot screenshot) error {
	if !shot.InBucket {
		if err := os.Remove(s.file(shot.Path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	bucket, err := s.open(ctx)
	if err != nil {
		return err
	}
	return bucket.Delete(ctx, shot.Path)
}

func (s *store) open(ctx context.Context) (*segments.ObjectStore, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bucket != nil {
		return s.bucket, nil
	}
	if !s.inBucket() {
		return nil, fmt.Errorf("object storage isn't configured any more")
	}
	bucket, err := segments.NewObjectStore(ctx, s.bucketURL)
	if err != nil {
		return nil, err
	}
	s.bucket = bucket
	return bucket, nil
}

func (s *store) file(path string) string {
	return filepath.Join(s.directory, filepath.FromSlash(path))
}
