// Package publiclayer builds the content of public Lambda layers.
//
// AWS shows the content of a public layer only to a signed request, and the
// simulator sends none. The publishers of the layers in the catalog build them
// from public packages, so the simulator does the same with the same files.
package publiclayer

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// tools/aws-public-layers/catalog.py writes the catalog.
//
//go:embed layers.json
var embedded []byte

const (
	packageLimit = 32 << 20  // bytes of one package file
	contentLimit = 250 << 20 // Lambda's limit for the files of a layer
)

type source struct{ URL, SHA256 string }

type catalog struct {
	Layers []struct {
		Name  string
		Files []string
	}
	Files map[string]source
}

var published = func() (c catalog) {
	if err := json.Unmarshal(embedded, &c); err != nil {
		panic(err)
	}
	return c
}()

var versionARN = regexp.MustCompile(`^arn:aws:lambda:[a-z0-9-]+:([0-9]{12}:layer:[A-Za-z0-9_-]+):([0-9]+)$`)

// Store keeps the packages that it has downloaded in one directory.
type Store struct {
	root    *os.Root
	client  *http.Client
	catalog catalog
	mu      sync.Mutex // one download of a package is enough
}

// Open uses a directory that only the owner can read or change. The proxies of
// the environment apply to downloads.
func Open(root *os.Root) *Store {
	return &Store{root: root, client: &http.Client{}, catalog: published}
}

// Close keeps the packages.
func (s *Store) Close() { _ = s.root.Close() }

// ErrUnknown says that the catalog lacks a layer version.
var ErrUnknown = errors.New("the simulator cannot prepare this layer version")

// Archive returns the zip file of a layer version. The same version always has
// the same bytes, so a caller can compare them with an earlier copy.
func (s *Store) Archive(ctx context.Context, arn string) ([]byte, error) {
	named := versionARN.FindStringSubmatch(arn)
	if named == nil {
		return nil, ErrUnknown
	}
	var files, versions []string
	for _, layer := range s.catalog.Layers {
		if layer.Name == named[1]+":"+named[2] {
			files = layer.Files
		}
		if version, ok := strings.CutPrefix(layer.Name, named[1]+":"); ok {
			versions = append(versions, version)
		}
	}
	if files == nil {
		if len(versions) != 0 {
			return nil, fmt.Errorf("%w, only %s of the same layer", ErrUnknown, strings.Join(versions, " and "))
		}
		return nil, ErrUnknown
	}
	contents := map[string]*zip.File{}
	var size uint64
	for _, name := range files {
		data, err := s.fetch(ctx, name)
		if err != nil {
			return nil, err
		}
		reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("the package %s is not a zip file", name)
		}
		for _, file := range reader.File {
			target := installed(file.Name)
			if target == "" {
				continue
			}
			if !fs.ValidPath(target) || contents[target] != nil {
				return nil, fmt.Errorf("the package %s has the unexpected file %q", name, file.Name)
			}
			if size += file.UncompressedSize64; size > contentLimit {
				return nil, fmt.Errorf("the packages of %s exceed 250 MiB", arn)
			}
			contents[target] = file
		}
	}
	return pack(contents)
}

// installed returns where pip puts a file of a wheel, below the directory of the
// layer, or "" for a file that the publisher leaves out.
func installed(name string) string {
	first, rest, _ := strings.Cut(name, "/")
	if strings.HasSuffix(first, ".data") {
		kind, file, _ := strings.Cut(rest, "/")
		if kind != "purelib" && kind != "platlib" {
			return "" // scripts, headers and data files
		}
		name = file
	}
	if name == "" || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".pyc") || slices.Contains(strings.Split(path.Dir(name), "/"), "tests") {
		return ""
	}
	return "python/" + name
}

// pack writes the files in one order and without their times.
func pack(contents map[string]*zip.File) ([]byte, error) {
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	names := make([]string, 0, len(contents))
	for name := range contents {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		if strings.HasSuffix(name, ".so") {
			header.SetMode(0o755)
		}
		target, err := writer.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		content, err := contents[name].Open()
		if err != nil {
			return nil, err
		}
		// The reader checks the size and the checksum of the entry.
		_, err = io.Copy(target, content)
		if err := errors.Join(err, content.Close()); err != nil {
			return nil, fmt.Errorf("the packaged file %q is damaged: %w", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// fetch returns a package, from the directory if an earlier call stored it. The
// digest in the catalog decides in both cases.
func (s *Store) fetch(ctx context.Context, name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from, ok := s.catalog.Files[name]
	if !ok {
		return nil, fmt.Errorf("the catalog lacks the package %s", name)
	}
	intact := func(data []byte) bool {
		digest := sha256.Sum256(data)
		return hex.EncodeToString(digest[:]) == from.SHA256
	}
	stored := from.SHA256 + ".whl"
	if info, err := s.root.Lstat(stored); err == nil && info.Mode().IsRegular() && info.Size() <= packageLimit {
		if data, err := s.root.ReadFile(stored); err == nil && intact(data) {
			return data, nil
		}
	}
	failed := func(reason any) error { return fmt.Errorf("cannot download the package %s: %v", name, reason) }
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, from.URL, nil)
	if err != nil {
		return nil, failed(err)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, failed(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, failed(response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, packageLimit+1))
	if err != nil {
		return nil, failed(err)
	}
	if !intact(data) {
		return nil, failed("its SHA-256 differs from the one in the catalog")
	}
	// A file under its final name is complete. Whoever replaces it writes the
	// same bytes.
	part := stored + ".part"
	_ = s.root.Remove(part)
	if err := s.root.WriteFile(part, data, 0o600); err != nil {
		return nil, fmt.Errorf("cannot keep the package %s: %w", name, err)
	}
	if err := s.root.Rename(part, stored); err != nil {
		return nil, fmt.Errorf("cannot keep the package %s: %w", name, err)
	}
	return data, nil
}
