package server

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// referenceFiles is the embedded API reference with one folder more for each
// catalog. A document in such a folder is rendered from the running engine when
// it is first read, so it cannot differ from what the engine serves. The file
// server treats both kinds of file alike.
type referenceFiles struct {
	fs.FS
	catalogs map[string]map[string]func() ([]byte, error)
}

// newReferenceFiles takes the documents of each catalog by folder and file name.
func newReferenceFiles(embedded fs.FS, catalogs map[string]map[string]func() any) referenceFiles {
	files := referenceFiles{FS: embedded, catalogs: map[string]map[string]func() ([]byte, error){}}
	for folder, documents := range catalogs {
		files.catalogs[folder] = map[string]func() ([]byte, error){}
		for name, document := range documents {
			files.catalogs[folder][name] = sync.OnceValues(func() ([]byte, error) {
				data, err := json.MarshalIndent(document(), "", " ")
				return append(data, '\n'), err
			})
		}
	}
	return files
}

func (f referenceFiles) Open(name string) (fs.File, error) {
	folder, file, inside := strings.Cut(name, "/")
	documents, generated := f.catalogs[folder]
	if !generated {
		return f.FS.Open(name)
	}
	if !inside {
		entries := []fs.DirEntry{}
		for _, file := range slices.Sorted(maps.Keys(documents)) {
			entries = append(entries, fs.FileInfoToDirEntry(referenceFile{name: file}))
		}
		return referenceFile{name: folder, entries: entries}, nil
	}
	render, ok := documents[file]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	data, err := render()
	if err != nil {
		return nil, err
	}
	return referenceFile{Reader: bytes.NewReader(data), name: file}, nil
}

// referenceFile is one rendered document, or the folder that lists them. As an
// embedded file does, it has no modification time.
type referenceFile struct {
	*bytes.Reader
	name    string
	entries []fs.DirEntry
}

func (f referenceFile) Stat() (fs.FileInfo, error)         { return f, nil }
func (f referenceFile) ReadDir(int) ([]fs.DirEntry, error) { return f.entries, nil }
func (f referenceFile) Close() error                       { return nil }
func (f referenceFile) Name() string                       { return f.name }
func (f referenceFile) IsDir() bool                        { return f.entries != nil }
func (f referenceFile) ModTime() time.Time                 { return time.Time{} }
func (f referenceFile) Sys() any                           { return nil }
func (f referenceFile) Mode() fs.FileMode {
	if f.IsDir() {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
