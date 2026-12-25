// Package container decides which containers the simulator can run, and prepares
// their files. It has no container runtime: a container runs when what it would
// run is a Python program, which the contained interpreter then runs.
package container

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	// MaxArchive is the most bytes of an archive with source.
	MaxArchive = 1 << 20
	// MaxFiles bounds the directory in memory that a program works in. The source
	// is in it.
	MaxFiles = 8 << 20
	// maxTemporary bounds /tmp.
	maxTemporary = 4 << 20
	maxWords     = 100
	maxCommand   = 32 << 10 // bytes of all words
	maxName      = 255      // bytes of the name of an image
)

// Workspace is the directory of the files that a program brings.
const (
	Workspace = "/workspace"
	temporary = "/tmp"
)

var image = regexp.MustCompile(`^(?:(?:docker\.io/)?library/|docker\.io/)?python:3\.12(?:` + regexp.QuoteMeta(strings.TrimPrefix(pythonruntime.Version, "3.12")) + `)?(?:-(?:slim|(?:slim-)?(?:bookworm|trixie)|alpine))?$`)

// IsPython reports whether an image is an official one of the Python version
// of the interpreter.
func IsPython(name string) bool { return len(name) <= maxName && image.MatchString(name) }

// ImageRule says which images IsPython takes.
const ImageRule = "The simulator has no container runtime. It runs Python programs of the official image python:3.12 or its slim and alpine variants, in its own interpreter."

// Program is what the words that start a container run.
type Program struct {
	Source string   `json:"source,omitempty"` // of python -c
	Argv   []string `json:"argv"`             // sys.argv, with -c, -m and the module, or a file
}

var interpreters = []string{"python", "python3", "python3.12", "/usr/local/bin/python", "/usr/local/bin/python3"}

// Read reads the words that start a container: its entrypoint and then its
// arguments. member names them in a refusal.
func Read(member string, words []string) (Program, error) {
	if len(words) > maxWords {
		return Program{}, rest.Invalid("%s: the simulator takes at most %d words.", member, maxWords)
	}
	size := 0
	for _, word := range words {
		if size += len(word); size > maxCommand || strings.ContainsRune(word, 0) {
			return Program{}, rest.Invalid("%s: the simulator takes at most %d bytes, without NUL.", member, maxCommand)
		}
	}
	if len(words) == 0 || !slices.Contains(interpreters, words[0]) {
		return Program{}, rest.Invalid("%s: the simulator runs only python, with a file, -c and source, or -m and a module after it. It has no shell and no other programs.", member)
	}
	words = words[1:]
	for len(words) > 0 && words[0] == "-u" { // The output is never kept back.
		words = words[1:]
	}
	switch {
	case len(words) == 0 || words[0] == "-" || (words[0] == "-c" || words[0] == "-m") && len(words) == 1:
		return Program{}, rest.Invalid("%s: python has no program to run.", member)
	case words[0] == "-c":
		return Program{Source: words[1], Argv: append([]string{"-c"}, words[2:]...)}, nil
	case strings.HasPrefix(words[0], "-") && words[0] != "-m":
		return Program{}, rest.Invalid("%s: the simulator does not have the option %.32q of python, only -c, -m and -u.", member, words[0])
	}
	return Program{Argv: words}, nil
}

// Runs returns the program with a directory as its working directory.
func (p Program) Runs(directory string) pythonruntime.Program {
	return pythonruntime.Program{Source: p.Source, Argv: p.Argv, Directory: directory}
}

// Runner runs Python in a contained sandbox, as pythonruntime.Runtime does.
type Runner interface {
	Run(context.Context, pythonruntime.Invocation) (pythonruntime.Result, error)
}

// Files returns the directories of a run: the workspace and an empty /tmp.
func Files(workspace *pythonruntime.Files) map[string]*pythonruntime.Files {
	return map[string]*pythonruntime.Files{Workspace: workspace, temporary: pythonruntime.NewFiles(maxTemporary)}
}

// Object is an archive with source in Cloud Storage.
type Object struct {
	Bucket, Name string
	Generation   int64 // 0 is the one that is there
}

// Fetch reads the archive of an object of the project, and its generation, and
// checks that it can be unpacked.
func Fetch(ctx context.Context, db *sql.DB, environment, project string, from Object) ([]byte, int64, error) {
	if from.Bucket == "" || from.Name == "" {
		return nil, 0, rest.Invalid("The source needs a bucket and an object.")
	}
	o, err := storage.ServeProjectObject(ctx, db, environment, project, from.Bucket, from.Name, MaxArchive)
	switch {
	case errors.Is(err, storage.ErrObjectNotFound):
		return nil, 0, rest.Invalid("The source gs://%.100s/%.1024s is not an object in a bucket of the project.", from.Bucket, from.Name)
	case errors.Is(err, storage.ErrObjectTooLarge):
		return nil, 0, rest.Invalid("The source is larger than the limit of the simulator, %d bytes.", MaxArchive)
	case err != nil:
		return nil, 0, err
	}
	if from.Generation != 0 && from.Generation != o.Generation {
		return nil, 0, rest.Invalid("The source object has the generation %d. The simulator keeps no older ones.", o.Generation)
	}
	_, err = Unpack(o.Data)
	return o.Data, o.Generation, err
}

// Unpack writes the files of a .zip or a .tar.gz into a new workspace.
func Unpack(archive []byte) (*pythonruntime.Files, error) {
	files := pythonruntime.NewFiles(MaxFiles)
	unreadable := rest.Invalid("The source is not a readable .zip or .tar.gz file.")
	put := func(name string, regular bool, content io.Reader) error {
		name = strings.TrimPrefix(name, "./")
		_, twice := files.Get(name)
		if !fs.ValidPath(name) || strings.Contains(name, "\\") || !regular || twice {
			return rest.Invalid("The source has a file that is not a regular one with a safe path of its own: %.200q.", name)
		}
		read, err := io.ReadAll(io.LimitReader(content, MaxFiles+1))
		if err != nil {
			return unreadable
		}
		switch err := files.Put(name, read); {
		case errors.Is(err, pythonruntime.ErrFilesFull):
			return rest.Invalid("The files of the source are more or larger than the limit of the simulator, %d bytes.", MaxFiles)
		case err != nil:
			return rest.Invalid("The source has a file with a path that the simulator does not take: %.200q.", name)
		}
		return nil
	}
	if !bytes.HasPrefix(archive, []byte{0x1f, 0x8b}) {
		z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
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
			err = put(file.Name, file.Mode().IsRegular(), content)
			content.Close()
			if err != nil {
				return nil, err
			}
		}
		return files, nil
	}
	expanded, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, unreadable
	}
	// The headers and the padding of a tar file take room besides its content.
	for t := tar.NewReader(io.LimitReader(expanded, 2*MaxFiles)); ; {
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
		if err := put(file.Name, file.Typeflag == tar.TypeReg, t); err != nil {
			return nil, err
		}
	}
}

// Variable reports whether a text can be the name of an environment variable.
func Variable(name string) bool { return len(name) <= 256 && variable.MatchString(name) }

var variable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
