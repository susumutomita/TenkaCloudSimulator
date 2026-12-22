package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"regexp"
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
	nativePydantic  = regexp.MustCompile(`^((?:.*/)?pydantic_core/_pydantic_core)\.[^/]*\.so$`)
	pydanticRelease = regexp.MustCompile(`^(?:.*/)?pydantic_core-([0-9][0-9A-Za-z.]*)\.dist-info/`)
	pydanticVersion = regexp.MustCompile(`(?m)^__version__ = ".*"$`)
)

// PortablePydantic replaces the native module of pydantic_core in a layer
// archive with one written in Python. Other archives come back unchanged.
func PortablePydantic(archive []byte) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	found, module := false, pydanticCore
	for _, file := range reader.File {
		found = found || nativePydantic.MatchString(file.Name)
		if release := pydanticRelease.FindStringSubmatch(file.Name); release != nil {
			// pydantic refuses a pydantic_core of another version.
			module = pydanticVersion.ReplaceAllLiteral(pydanticCore, []byte(`__version__ = "`+release[1]+`"`))
		}
	}
	if !found {
		return archive, nil
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, file := range reader.File {
		if native := nativePydantic.FindStringSubmatch(file.Name); native != nil {
			target, err := writer.CreateHeader(&zip.FileHeader{Name: native[1] + ".py", Method: zip.Deflate})
			if err != nil {
				return nil, err
			}
			if _, err := target.Write(module); err != nil {
				return nil, err
			}
		} else if err := writer.Copy(file); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
