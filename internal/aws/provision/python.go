package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

const typingLimit = 1 << 20

// The emulator runs Python functions in an interpreter that cannot load native
// modules. pydantic needs one, and Powertools for AWS needs pydantic to
// validate requests.
//
//go:embed pydantic_core.py
var pydanticCore []byte

// pythonCompat replaces pkgutil, whose get_data reads no file of a function or
// a layer in the emulator.
//
//go:embed python_pkgutil.py
var pythonCompat []byte

// pythonRuntime is the package that the handler of a function names first. It
// makes a threading.Timer wait, which the emulator runs at its start.
//
//go:embed python_runtime.py
var pythonRuntime []byte

var (
	// Every environment of a function holds its own copy of the layers.
	nativeModule     = regexp.MustCompile(`\.so(\.[0-9]+)*$`)
	nativePydantic   = regexp.MustCompile(`^((?:.*/)?)pydantic_core/_pydantic_core\.(?:[^/]*\.)?so$`)
	pydanticRelease  = regexp.MustCompile(`^((?:.*/)?)pydantic_core-([^/]*)\.dist-info/`)
	typingExtensions = regexp.MustCompile(`^(?:.*/)?typing_extensions\.py$`)
	// The emulator tells the version of the runtime, but its typing module is
	// that of a later one. Its type variables have defaults and are read-only.
	typingDefaults  = regexp.MustCompile(`(?m)^_PEP_696_IMPLEMENTED = sys\.version_info >= \(3, 13, 0, "beta"\)$`)
	pydanticOwn     = regexp.MustCompile(`(?m)^__version__ = "(.*)"$`)
	pydanticVersion = string(pydanticOwn.FindSubmatch(pydanticCore)[1])
	// pydanticVersions are those that the module can stand in for. 2.50.4 has
	// two other results: each TzInfo(0) is a new object, and a complex number in
	// text passes validate_python(strict=True). The other changes after it are
	// about garbage collection.
	pydanticVersions = []string{"2.50.4", pydanticVersion}
)

// PortableLayer replaces the native module of pydantic_core in a layer archive
// with one written in Python, leaves out all other native modules, and lets
// typing_extensions use the type variables that the emulator has in every
// runtime. Other archives come back unchanged. A layer can hold a package
// directory for each version of Python.
func PortableLayer(archive []byte) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	releases, written, versions, changes, empty := map[string][]string{}, map[string]bool{}, map[string]string{}, false, true
	for _, file := range reader.File {
		if release := pydanticRelease.FindStringSubmatch(file.Name); release != nil && !slices.Contains(releases[release[1]], release[2]) {
			releases[release[1]] = append(releases[release[1]], release[2])
		}
	}
	for _, file := range reader.File {
		changes = changes || typingExtensions.MatchString(file.Name) || nativeModule.MatchString(file.Name)
		empty = empty && nativeModule.MatchString(file.Name) && !nativePydantic.MatchString(file.Name)
		native := nativePydantic.FindStringSubmatch(file.Name)
		if native == nil {
			continue
		}
		// Another version can have other results, and pydantic refuses it.
		found := releases[native[1]]
		if len(found) != 1 || !slices.Contains(pydanticVersions, found[0]) {
			return nil, fmt.Errorf("the layer has the versions %q of pydantic_core in %q, but TenkaCloud Simulator can only replace the versions %s", found, native[1], strings.Join(pydanticVersions, " and "))
		}
		written[pydanticModule(file.Name)], versions[pydanticModule(file.Name)] = false, found[0]
	}
	if !changes || empty {
		return archive, nil
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, file := range reader.File {
		// Builds for several platforms, or a module in Python, can share a directory.
		name := pydanticModule(file.Name)
		done, replaced := written[name]
		if done || !replaced && nativeModule.MatchString(name) {
			continue
		}
		// pydantic compares the version of the module with the one that it needs.
		content := pydanticOwn.ReplaceAll(pydanticCore, fmt.Appendf(nil, "__version__ = %q", versions[name]))
		if !replaced {
			if content, err = laterTyping(file); err != nil {
				return nil, err
			}
			if content == nil {
				if err := writer.Copy(file); err != nil {
					return nil, err
				}
				continue
			}
		}
		target, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			return nil, err
		}
		if _, err := target.Write(content); err != nil {
			return nil, err
		}
		if replaced {
			written[name] = true
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// laterTyping returns typing_extensions with the type variables of the runtime,
// or nil for every other file.
func laterTyping(file *zip.File) ([]byte, error) {
	if !typingExtensions.MatchString(file.Name) || file.UncompressedSize64 > typingLimit {
		return nil, nil
	}
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	changed := typingDefaults.ReplaceAll(content, []byte("$0 or hasattr(typing.TypeVar, \"has_default\")"))
	if bytes.Equal(changed, content) {
		return nil, nil
	}
	return changed, nil
}

// pydanticModule returns the name of the module in Python that takes the place
// of a native one, or the name itself.
func pydanticModule(name string) string {
	return nativePydantic.ReplaceAllString(name, "${1}pydantic_core/_pydantic_core.py")
}
