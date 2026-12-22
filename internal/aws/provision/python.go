package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"fmt"
	"regexp"
	"slices"
)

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

var (
	nativePydantic  = regexp.MustCompile(`^((?:.*/)?)pydantic_core/_pydantic_core\.(?:[^/]*\.)?so$`)
	pydanticRelease = regexp.MustCompile(`^((?:.*/)?)pydantic_core-([^/]*)\.dist-info/`)
	pydanticVersion = string(regexp.MustCompile(`(?m)^__version__ = "(.*)"$`).FindSubmatch(pydanticCore)[1])
)

// PortablePydantic replaces the native module of pydantic_core in a layer
// archive with one written in Python. Other archives come back unchanged. A
// layer can hold a package directory for each version of Python.
func PortablePydantic(archive []byte) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	releases, written := map[string][]string{}, map[string]bool{}
	for _, file := range reader.File {
		if release := pydanticRelease.FindStringSubmatch(file.Name); release != nil && !slices.Contains(releases[release[1]], release[2]) {
			releases[release[1]] = append(releases[release[1]], release[2])
		}
	}
	for _, file := range reader.File {
		native := nativePydantic.FindStringSubmatch(file.Name)
		if native == nil {
			continue
		}
		// Another version can have other results, and pydantic refuses it.
		if found := releases[native[1]]; !slices.Equal(found, []string{pydanticVersion}) {
			return nil, fmt.Errorf("the layer has the versions %q of pydantic_core in %q, but TenkaCloud Simulator can only replace version %s", found, native[1], pydanticVersion)
		}
		written[pydanticModule(file.Name)] = false
	}
	if len(written) == 0 {
		return archive, nil
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, file := range reader.File {
		// Builds for several platforms, or a module in Python, can share a directory.
		name := pydanticModule(file.Name)
		done, replaced := written[name]
		if done {
			continue
		}
		if !replaced {
			if err := writer.Copy(file); err != nil {
				return nil, err
			}
			continue
		}
		target, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			return nil, err
		}
		if _, err := target.Write(pydanticCore); err != nil {
			return nil, err
		}
		written[name] = true
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// pydanticModule returns the name of the module in Python that takes the place
// of a native one, or the name itself.
func pydanticModule(name string) string {
	return nativePydantic.ReplaceAllString(name, "${1}pydantic_core/_pydantic_core.py")
}
