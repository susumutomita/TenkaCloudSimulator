package cloudfunctions

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

//go:embed guest.py
var guest []byte

// The provider's module in the bundle of a function.
const (
	guestFile    = "_tcsim_functions.py"
	guestHandler = "_tcsim_functions.handle"
)

// Both follow the limits of the interpreter and leave room for guest.py.
const (
	maxFiles    = 63
	maxExpanded = pythonruntime.MaxExpandedBytes - 32<<10
)

// provided are the packages of which guest.py has a part.
var provided = map[string]bool{"functions-framework": true, "flask": true, "markupsafe": true, "cloudevents": true}

// fetch reads the archive of a source and returns its files as a ZIP of their
// own, so that a later change of the object does not change the function. It
// notes the generation that it read.
func (e *Engine) fetch(ctx context.Context, from storageSource) ([]byte, storageSource, error) {
	if from.Bucket == "" || from.Object == "" {
		return nil, from, rest.Invalid("buildConfig.source.storageSource needs a bucket and an object.")
	}
	o, err := storage.ServeProjectObject(ctx, e.region.DB, e.config.Environment, e.config.Project, from.Bucket, from.Object, pythonruntime.MaxCodeBytes)
	switch {
	case errors.Is(err, storage.ErrObjectNotFound):
		return nil, from, rest.Invalid("The source gs://%.100s/%.1024s is not an object in a bucket of the project.", from.Bucket, from.Object)
	case errors.Is(err, storage.ErrObjectTooLarge):
		return nil, from, rest.Invalid("The source is larger than the limit of the simulator, %d bytes.", pythonruntime.MaxCodeBytes)
	case err != nil:
		return nil, from, err
	}
	generation := strconv.FormatInt(o.Generation, 10)
	if from.Generation != "" && from.Generation != generation {
		return nil, from, rest.Invalid("The source object has the generation %s. The simulator keeps no older ones.", generation)
	}
	from.Generation = generation
	files, err := unpack(o.Data)
	if err != nil {
		return nil, from, err
	}
	if files["main.py"] == nil {
		return nil, from, rest.Invalid("The source has no main.py at its root.")
	}
	if err := checkRequirements(files["requirements.txt"]); err != nil {
		return nil, from, err
	}
	code, err := pack(files)
	return code, from, err
}

// unpack reads the files of a .zip or a .tar.gz.
func unpack(data []byte) (map[string][]byte, error) {
	files, left := map[string][]byte{}, int64(maxExpanded)
	unreadable := rest.Invalid("The source is not a readable .zip or .tar.gz file.")
	add := func(name string, regular bool, content io.Reader) error {
		name = strings.TrimPrefix(name, "./")
		top, _, _ := strings.Cut(strings.TrimSuffix(name, ".py"), "/")
		switch {
		case !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") || !regular || files[name] != nil:
			return rest.Invalid("The source has a file that is not a regular one with a safe path of its own: %.200q.", name)
		case !strings.HasSuffix(name, ".py") && !pythonruntime.PackageMetadata(name):
			return rest.Invalid("The source has the file %.200q. The simulator takes only Python files and requirements.txt.", name)
		case strings.HasPrefix(top, "_tcsim") || provided[strings.ReplaceAll(top, "_", "-")]:
			return rest.Invalid("The source has a module %.200q of its own. The simulator provides it.", top)
		case len(files) == maxFiles:
			return rest.Invalid("The source has more than %d files.", maxFiles)
		}
		read, err := io.ReadAll(io.LimitReader(content, left+1))
		if err != nil {
			return unreadable
		}
		if left -= int64(len(read)); left < 0 {
			return rest.Invalid("The files of the source are larger than the limit of the simulator, %d bytes.", maxExpanded)
		}
		files[name] = read
		return nil
	}
	if !bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, unreadable
		}
		for _, file := range z.File {
			if file.FileInfo().IsDir() {
				continue
			}
			content, err := file.Open()
			if err != nil {
				return nil, unreadable
			}
			err = add(file.Name, file.Mode().IsRegular(), content)
			content.Close()
			if err != nil {
				return nil, err
			}
		}
		return files, nil
	}
	expanded, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, unreadable
	}
	// The headers and the padding of a tar file take room besides its content.
	for t := tar.NewReader(io.LimitReader(expanded, 2*pythonruntime.MaxExpandedBytes)); ; {
		file, err := t.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, unreadable
		}
		if file.Typeflag == tar.TypeDir || file.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if err := add(file.Name, file.Typeflag == tar.TypeReg, t); err != nil {
			return nil, err
		}
	}
}

var requirement = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)\s*(\[[^\]]*\]\s*)?([<>=!~;].*)?$`)

// checkRequirements refuses a package that no one would install.
func checkRequirements(file []byte) error {
	for line := range strings.Lines(string(file)) {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		parts := requirement.FindStringSubmatch(line)
		if parts == nil || !provided[strings.ToLower(strings.ReplaceAll(parts[1], "_", "-"))] {
			return rest.Invalid("requirements.txt: the simulator installs no packages, so it cannot serve %.200q. It provides parts of %s.",
				line, strings.Join(slices.Sorted(maps.Keys(provided)), ", "))
		}
	}
	return nil
}

func pack(files map[string][]byte) ([]byte, error) {
	var packed bytes.Buffer
	z := zip.NewWriter(&packed)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := z.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	bundled, err := pythonruntime.WithModule(packed.Bytes(), guestFile, guest, guestHandler)
	if err != nil {
		return nil, rest.Invalid("The source does not fit into the interpreter of the simulator: %v.", err)
	}
	return bundled, nil
}
