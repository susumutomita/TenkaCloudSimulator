package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
)

// BuildSourceReader resolves exactly one S3 object under the project's role.
// The boolean reports whether a readable object was found. Internal failures abort the
// transaction instead of persisting a misleading build status.
type BuildSourceReader func(ctx context.Context, tx *sql.Tx, region, role, bucket, key string) ([]byte, bool, error)

const (
	MaxBuildSourceBytes = 16 << 20
	cbMaxExpanded       = 64 << 20
	cbMaxFiles          = 8192
)

// cbSourceLimits bounds a ZIP archive and what it holds.
type cbSourceLimits struct {
	archive, expanded int64
	files             int
}

var cbWorkerLimits = cbSourceLimits{MaxBuildSourceBytes, cbMaxExpanded, cbMaxFiles}

var (
	errBuildRuntime = errors.New("runtime-versions requires a build runtime the simulator does not provide")
	cbLocation      = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]/[a-zA-Z0-9._/-]+$`)
	cbTestFile      = regexp.MustCompile(`^test -([fs]) ([a-zA-Z0-9._/-]+)(?: \|\| exit ([1-9][0-9]{0,2}))?$`)
	cbExit          = regexp.MustCompile(`^exit (0|[1-9][0-9]{0,2})$`)
)

func cbSourceLocation(location string) bool {
	bucket, key, _ := strings.Cut(location, "/")
	return len(key) <= 1024 && cbLocation.MatchString(location) && !strings.Contains(bucket, "..") && fs.ValidPath(location)
}

type cbSourceFiles map[string]int64

// cbSpecFile is the file of the source that a buildspec setting names, or "" if
// the setting is the buildspec itself.
func cbSpecFile(spec string) string {
	if spec == "" {
		return "buildspec.yml"
	}
	if !strings.ContainsAny(spec, "\n\r") && fs.ValidPath(spec) && (strings.HasSuffix(spec, ".yml") || strings.HasSuffix(spec, ".yaml")) {
		return spec
	}
	return ""
}

// The archive never touches the host file system. Drain every member to check
// CRC and size, but retain only sizes and a single buildspec of at most
// maxSpec bytes.
func cbUnpack(data []byte, spec string, maxSpec uint64, limits cbSourceLimits) (cbSourceFiles, string, error) {
	bad := errors.New("source must be a bounded ZIP of unambiguous regular files")
	if int64(len(data)) > limits.archive {
		return nil, "", bad
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) == 0 || len(z.File) > limits.files {
		return nil, "", bad
	}
	specFile := cbSpecFile(spec)
	if specFile != "" {
		spec = ""
	}
	files := cbSourceFiles{}
	dirs := map[string]bool{}
	seen := map[string]bool{}
	var total int64
	for _, f := range z.File {
		name := strings.TrimSuffix(f.Name, "/")
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") || len(name) > 1024 || f.Flags&1 != 0 || f.NonUTF8 || f.UncompressedSize64 > uint64(limits.expanded-total) {
			return nil, "", bad
		}
		if seen[name] || strings.Count(name, "/") > 64 {
			return nil, "", bad
		}
		seen[name] = true
		for i := 0; i < len(name); i++ {
			if name[i] != '/' {
				continue
			}
			if _, conflict := files[name[:i]]; conflict {
				return nil, "", bad
			}
			dirs[name[:i]] = true
		}
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, "", bad
		}
		if f.FileInfo().IsDir() {
			if f.UncompressedSize64 != 0 {
				return nil, "", bad
			}
			dirs[name] = true
			continue
		}
		if !f.Mode().IsRegular() || dirs[name] {
			return nil, "", bad
		}
		var selected bytes.Buffer
		var sink io.Writer = io.Discard
		if name == specFile {
			if f.UncompressedSize64 > maxSpec {
				return nil, "", bad
			}
			sink = &selected
		}
		rc, err := f.Open()
		if err != nil {
			return nil, "", bad
		}
		n, err := io.Copy(sink, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
		closeErr := rc.Close()
		if err != nil || closeErr != nil || uint64(n) != f.UncompressedSize64 {
			return nil, "", bad
		}
		total += n
		files[name] = n
		if name == specFile {
			spec = selected.String()
		}
	}
	if len(files) == 0 || strings.TrimSpace(spec) == "" {
		return nil, "", errors.New("source or buildspec is missing")
	}
	return files, spec, nil
}

func (q *request) cbDownload(tx *sql.Tx, settings *cbSettings) error {
	source := settings.snapshot["source"].(map[string]any)
	if dataText(source["type"]) != "S3" {
		return nil
	}
	bucket, key, _ := strings.Cut(dataText(source["location"]), "/")
	data, found, err := q.e.cfg.CodeBuildSource(q.ctx, tx, q.region, dataText(settings.snapshot["serviceRole"]), bucket, key)
	if err != nil {
		return err
	}
	if !found {
		settings.plan[0].SourceError = "S3 source could not be read under the project service role"
		return nil
	}
	files, spec, err := cbUnpack(data, dataText(source["buildspec"]), cbMaxBuildspec, cbWorkerLimits)
	if err != nil {
		settings.plan[0].SourceError = err.Error()
		return nil
	}
	plan, err := cbSourceBuildspec(spec, files)
	if errors.Is(err, errBuildRuntime) {
		if q.e.cfg.BuildRunner != nil {
			job, err := q.cbNodeBuild(data, spec, settings.snapshot)
			if err != nil {
				return err
			}
			settings.guest = job
			// An interrupted worker must never be reported as a success.
			settings.plan[2] = cbPhase{Seconds: 20, Failed: cbWorkerFailure}
			return nil
		}
		settings.plan[0].Failed = errBuildRuntime.Error()
		return nil
	}
	if err != nil {
		settings.plan[0].SourceError = "Unsupported or invalid source buildspec"
		return nil
	}
	settings.plan = plan
	return nil
}

// Source checks inspect the actual uncompressed file sizes, without evaluating
// a shell command, invoking a runtime or consulting the host file system.
func (files cbSourceFiles) command(text string) (int64, bool, error) {
	cmd := strings.Trim(text, " ")
	if files != nil {
		if m := cbTestFile.FindStringSubmatch(cmd); m != nil && len(m[2]) <= 1024 && fs.ValidPath(m[2]) {
			if n, _ := strconv.Atoi(m[3]); n > 255 {
				return 0, false, errors.New("exit status exceeds 255")
			}
			size, ok := files[m[2]]
			return 0, !ok || m[1] == "s" && size == 0, nil
		}
		if m := cbExit.FindStringSubmatch(cmd); m != nil {
			n, _ := strconv.Atoi(m[1])
			if n == 0 || n > 255 {
				return 0, false, errors.New("only terminal nonzero exit statuses 1..255 are supported")
			}
			return 0, true, nil
		}
	}
	return cbCommand(text)
}
func cbExitStatus(cmd string) string {
	if m := cbExit.FindStringSubmatch(cmd); m != nil {
		return m[1]
	}
	if m := cbTestFile.FindStringSubmatch(cmd); m != nil && m[3] != "" {
		return m[3]
	}
	return "1"
}
