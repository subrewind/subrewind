// SPDX-License-Identifier: AGPL-3.0-only

package application

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/subrewind/subrewind/internal/domain"
	"github.com/subrewind/subrewind/internal/domain/library"
)

// stubDirRepo is an in-memory MediaDirectoryRepository recording Create calls,
// just enough for DirectoryService.Create.
type stubDirRepo struct {
	byPath   map[library.MediaPath]*library.MediaDirectory
	created  *library.MediaDirectory
	nextID   int64
	notFound bool // FindByPath always reports ErrNotFound
}

func newStubDirRepo() *stubDirRepo {
	return &stubDirRepo{byPath: map[library.MediaPath]*library.MediaDirectory{}, nextID: 1}
}

func (r *stubDirRepo) List(_ domain.Context, _ domain.OwnerID) ([]library.MediaDirectory, error) {
	return nil, nil
}

func (r *stubDirRepo) Get(_ domain.Context, _ domain.OwnerID, id int64) (*library.MediaDirectory, error) {
	if r.created != nil && r.created.ID == id {
		return r.created, nil
	}
	return nil, domain.ErrNotFound
}

func (r *stubDirRepo) FindByPath(_ domain.Context, _ domain.OwnerID, path library.MediaPath) (*library.MediaDirectory, error) {
	if d, ok := r.byPath[path]; ok {
		return d, nil
	}
	return nil, domain.ErrNotFound
}

func (r *stubDirRepo) Create(_ domain.Context, d *library.MediaDirectory) error {
	if r.notFound {
		return nil
	}
	d.ID = r.nextID
	r.nextID++
	cp := *d
	r.byPath[d.Path] = &cp
	r.created = &cp
	return nil
}

func (r *stubDirRepo) Update(_ domain.Context, _ *library.MediaDirectory) error { return nil }

func (r *stubDirRepo) Delete(_ domain.Context, _ domain.OwnerID, _ int64) error { return nil }

// TestDirectoryCreateStoresPathVerbatim: the server never rewrites a client's
// path — the web client cleans shell-quoted input before submitting, a direct
// API caller does not. A shell-escaped path is stored as sent; it simply fails
// the existence check the same way any wrong path does.
func TestDirectoryCreateStoresPathVerbatim(t *testing.T) {
	escaped := filepath.Join(t.TempDir(), `DC\'s\ Show\ \(2016\)`)
	if _, err := os.Stat(escaped); !os.IsNotExist(err) {
		t.Fatalf("precondition: escaped variant %q must not exist on disk", escaped)
	}
	repo := newStubDirRepo()
	svc := NewDirectoryService(repo, domain.RealClock())
	d, err := svc.Create(context.Background(), 1, DirectoryCreateInput{Path: escaped})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("Create(escaped) error = %v, want ErrInvalid", err)
	}
	if d != nil || repo.created != nil {
		t.Error("Create(escaped) must not persist anything")
	}

	// A path the caller already cleaned is stored verbatim — no re-normalizing
	// beyond the storage-side trailing-slash trim.
	real := filepath.Join(t.TempDir(), "DC's Show (2016)")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err = svc.Create(context.Background(), 1, DirectoryCreateInput{Path: real})
	if err != nil {
		t.Fatalf("Create error = %v, want nil", err)
	}
	if string(d.Path) != real {
		t.Errorf("stored path = %q, want verbatim %q", d.Path, real)
	}
}

// TestDirectoryCreateRejectsMissingPath: a path that does not exist must fail
// at create time (422 with a specific message) instead of registering a
// directory whose scan fails hours later.
func TestDirectoryCreateRejectsMissingPath(t *testing.T) {
	repo := newStubDirRepo()
	svc := NewDirectoryService(repo, domain.RealClock())
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	d, err := svc.Create(context.Background(), 1, DirectoryCreateInput{Path: missing})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("Create(missing) error = %v, want ErrInvalid", err)
	}
	if err != nil && err.Error() == domain.ErrInvalid.Error() {
		t.Errorf("Create(missing) must name the reason, got bare %q", err.Error())
	}
	if d != nil {
		t.Errorf("Create(missing) must not return a directory, got %+v", d)
	}
	if repo.created != nil {
		t.Errorf("Create(missing) must not persist anything, got %+v", repo.created)
	}
}

// TestDirectoryCreateRejectsFile: the path exists but is a file, not a
// directory — same ErrInvalid family, its own reason.
func TestDirectoryCreateRejectsFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a-file.mp4")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := newStubDirRepo()
	svc := NewDirectoryService(repo, domain.RealClock())
	d, err := svc.Create(context.Background(), 1, DirectoryCreateInput{Path: file})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("Create(file) error = %v, want ErrInvalid", err)
	}
	if d != nil || repo.created != nil {
		t.Error("Create(file) must not persist anything")
	}
}

// TestDirectoryCreateRejectsRelativePath: the server resolves nothing, so a
// relative path would silently depend on the process working directory.
func TestDirectoryCreateRejectsRelativePath(t *testing.T) {
	repo := newStubDirRepo()
	svc := NewDirectoryService(repo, domain.RealClock())
	d, err := svc.Create(context.Background(), 1, DirectoryCreateInput{Path: "videos/tv"})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("Create(relative) error = %v, want ErrInvalid", err)
	}
	if d != nil || repo.created != nil {
		t.Error("Create(relative) must not persist anything")
	}
}

// Control: an existing directory with a plain path is still accepted.
func TestDirectoryCreateAcceptsExistingDirectory(t *testing.T) {
	real := t.TempDir()
	repo := newStubDirRepo()
	svc := NewDirectoryService(repo, domain.RealClock())
	d, err := svc.Create(context.Background(), 1, DirectoryCreateInput{Path: real})
	if err != nil {
		t.Fatalf("Create(existing) error = %v, want nil", err)
	}
	if string(d.Path) != real {
		t.Errorf("stored path = %q, want %q", d.Path, real)
	}
}
