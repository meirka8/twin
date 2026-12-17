package main

import (
	"context"
	"io"
	"io/fs"
	"path"
	"strings"
)

// memSource is a read-only Source kept in memory, standing in for the archives and remote
// filesystems to come: a pane on it must work without touching the disk.
type memSource struct {
	files map[string]string     // Path → content; directories are implied by the paths
	heads map[string]folderHead // Path of a folder → its HEAD, for folder branches
}

var _ folderHeadSource = (*memSource)(nil)

// FolderHeads returns the heads of the folders asked about, from s.heads.
func (s *memSource) FolderHeads(_ context.Context, _ string, _ fileID, folders []file) map[string]folderHead {
	heads := map[string]folderHead{}
	for _, f := range folders {
		if h, ok := s.heads[f.Path]; ok && f.IsDir && !f.IsSymlink && !f.IsParent {
			heads[f.Path] = h
		}
	}
	return heads
}

func (s *memSource) List(dir string) ([]file, error) {
	var files []file
	seen := map[string]bool{}
	for p := range s.files {
		rel, ok := strings.CutPrefix(p, strings.TrimSuffix(dir, "/")+"/")
		if !ok {
			continue
		}
		name, _, isDir := strings.Cut(rel, "/")
		if !seen[name] {
			seen[name] = true
			files = append(files, file{Name: name, Path: path.Join(dir, name), IsDir: isDir})
		}
	}
	if len(files) == 0 && dir != "/" {
		return nil, fs.ErrNotExist
	}
	return files, nil
}

func (s *memSource) Parent(dir string) (string, bool) { return path.Dir(dir), dir != "/" }

func (s *memSource) Open(p string) (io.ReadCloser, error) {
	content, ok := s.files[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(strings.NewReader(content)), nil
}
