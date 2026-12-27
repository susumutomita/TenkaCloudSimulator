package catalog

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Simulator limits of the artifacts of a container build, in bytes.
const (
	// MaxBuildObjectBytes bounds an object that a build in a container reads or
	// writes. Everything is held in memory, so these are far below AWS.
	MaxBuildObjectBytes = 256 << 20
	cbMaxArtifacts      = 1 << 30
)

// cbContainerRun drives one build. Only its goroutine writes the course.
type cbContainerRun struct {
	q                            *request
	job                          *cbContainerJob
	host                         BuildHost
	id, project, arn, projectARN string
	encryptionKey, logStream     string
	start, end, number, timeout  int64 // times in milliseconds
	state                        cbRun
	env                          map[string]string
	failed                       bool
}

func (r *cbContainerRun) now() int64 { return r.q.now().UnixMilli() }

func (r *cbContainerRun) log(format string, args ...any) {
	r.host.Log("[Container] " + r.q.now().Format("2006/01/02 15:04:05.000000") + " " + fmt.Sprintf(format, args...))
}

// save stores the course. A stopped or deleted build keeps its stored state.
func (r *cbContainerRun) save() error {
	plan, err := json.Marshal(r.state)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = r.q.e.store.db.ExecContext(ctx, "UPDATE aws_codebuild_builds SET plan=?, end_ms=? WHERE region=? AND id=? AND stop_ms IS NULL", string(plan), r.end, r.q.region, r.id)
	return err
}

// cbInterrupted is the status of a build whose context ended.
func cbInterrupted(ctx context.Context) string {
	switch context.Cause(ctx) {
	case nil:
		return ""
	case errBuildTimeout:
		return "TIMED_OUT"
	case errBuildStopped:
		return "STOPPED"
	}
	return "FAULT"
}

// phase records one phase around its work and reports whether it succeeded.
func (r *cbContainerRun) phase(ctx context.Context, kind string, work func() error) bool {
	if cbInterrupted(ctx) != "" {
		return false
	}
	r.state.Phases = append(r.state.Phases, cbRunPhase{Kind: kind, Status: "IN_PROGRESS", Start: r.now()})
	err := r.save()
	if err == nil {
		if watcher, ok := r.host.(BuildWatcher); ok {
			watcher.Reached(kind)
		}
		r.log("Entering phase %s", kind)
		err = work()
	}
	phase := &r.state.Phases[len(r.state.Phases)-1]
	phase.End, phase.Status = max(r.now(), phase.Start), "SUCCEEDED"
	var failure *BuildFailure
	switch status := cbInterrupted(ctx); {
	case status != "":
		phase.Status = status
	case errors.As(err, &failure):
		phase.Status, phase.Code, phase.Message = "FAILED", failure.Code, failure.Message
	case err != nil:
		phase.Status, phase.Code, phase.Message = "FAILED", "CLIENT_ERROR", err.Error()
	}
	r.failed = r.failed || phase.Status != "SUCCEEDED"
	r.log("Phase complete: %s State: %s", kind, phase.Status)
	r.log("Phase context status code: %s Message: %s", phase.Code, phase.Message)
	return phase.Status == "SUCCEEDED"
}

// wait keeps a build in QUEUED until its turn. Its timeout begins only then. A
// build that reads as TIMED_OUT by the engine clock never runs any more, even
// when its turn comes before the timer ends.
func (r *cbContainerRun) wait(ctx context.Context, turn <-chan struct{}) (context.Context, context.CancelFunc) {
	if phase := &r.state.Phases[len(r.state.Phases)-1]; phase.Status == "IN_PROGRESS" {
		if watcher, ok := r.host.(BuildWatcher); ok {
			watcher.Reached(phase.Kind)
		}
		queued, stop := context.WithTimeoutCause(ctx, time.Duration(r.end-r.start)*time.Millisecond, errBuildTimeout)
		select {
		case <-queued.Done():
			return queued, stop
		case <-turn:
			stop()
		}
		now := max(r.now(), phase.Start)
		if now >= r.end {
			late, end := context.WithCancelCause(ctx)
			end(errBuildTimeout)
			return late, func() { end(nil) }
		}
		phase.Status, phase.End = "SUCCEEDED", now
		r.end = phase.End + r.timeout
	}
	return context.WithTimeoutCause(ctx, time.Duration(r.timeout)*time.Millisecond, errBuildTimeout)
}

func (r *cbContainerRun) main(ctx context.Context, turn <-chan struct{}) {
	defer r.host.Close()
	ctx, stop := r.wait(ctx, turn)
	defer stop()
	r.course(ctx)
	r.state.Status = "SUCCEEDED"
	if r.failed {
		r.state.Status = "FAILED"
	}
	now := r.now()
	if status := cbInterrupted(ctx); status != "" {
		r.state.Status = status
	} else if now >= r.end {
		r.state.Status = "TIMED_OUT"
	}
	// The container is gone before the build reads as complete.
	r.host.Close()
	if r.state.Status != "TIMED_OUT" {
		r.end = min(r.now(), r.end)
	}
	for try := 0; r.save() != nil && try < 3; try++ {
		time.Sleep(time.Second)
	}
	if watcher, ok := r.host.(BuildWatcher); ok {
		message := ""
		if i := slices.IndexFunc(r.state.Phases, func(p cbRunPhase) bool { return p.Status != "SUCCEEDED" }); i >= 0 {
			message = r.state.Phases[i].Message
		}
		watcher.Ended(r.state.Status, message)
	}
}

// course follows the documented phase transitions: a failed INSTALL or
// PRE_BUILD ends the commands, a failed BUILD still runs POST_BUILD, and
// UPLOAD_ARTIFACTS is attempted once the build phase was reached.
func (r *cbContainerRun) course(ctx context.Context) {
	if !r.phase(ctx, "PROVISIONING", func() (err error) {
		r.env, err = r.host.Open(ctx)
		return err
	}) || !r.phase(ctx, "DOWNLOAD_SOURCE", func() error { return r.prepare(ctx) }) {
		return
	}
	built := false
	for i, spec := range r.job.spec.phases {
		built = built || i == 2
		if !r.phase(ctx, cbPhaseTypes[i], func() error { return r.commands(ctx, spec) }) &&
			(spec.onFailure == "ABORT" || spec.onFailure == "" && i < 2) {
			break
		}
	}
	if ctx.Err() == nil {
		// The shell ends with the last command. An EXIT trap of the build runs now.
		_, _ = r.host.Run(ctx, r.job.spec.shell, "exit\n", nil, nil)
	}
	if built {
		r.phase(ctx, "UPLOAD_ARTIFACTS", func() error { return r.upload(ctx) })
	}
	r.phase(ctx, "FINALIZING", func() error { return r.export(ctx) })
}

// prepare downloads the source, reads its buildspec, resolves the variables
// and gives the shell its first environment.
func (r *cbContainerRun) prepare(ctx context.Context) error {
	files := []BuildFile{{Path: cbSourceDir, Mode: 0o755, Directory: true}, {Path: path.Dir(cbStateFile), Mode: 0o755, Directory: true}}
	if r.job.bucket != "" {
		data, err := r.host.Object(ctx, r.job.bucket, r.job.key)
		if err != nil {
			return err
		}
		source, spec, err := []BuildFile(nil), "", error(nil)
		if reference := cbReferenceOf(data); reference != nil && r.job.pipeline != nil {
			source, spec, err = r.clone(ctx, reference)
		} else {
			source, spec, err = cbSourceTree(data, r.job.buildspec)
		}
		if err != nil {
			var failure *BuildFailure
			if errors.As(err, &failure) {
				return failure
			}
			return &BuildFailure{"CLIENT_ERROR", err.Error()}
		}
		if r.job.spec, err = cbContainerSpec(spec); err != nil {
			return &BuildFailure{"YAML_FILE_ERROR", err.Error()}
		}
		files = append(files, source...)
	}
	links := ""
	files = slices.DeleteFunc(files, func(f BuildFile) bool {
		if f.Link != "" {
			links += "ln -s -- " + cbQuote(f.Link) + " " + cbQuote(f.Path) + "\n"
		}
		return f.Link != ""
	})
	if err := r.host.Place(ctx, files); err != nil {
		return err
	}
	if links != "" {
		if code, err := r.host.Run(ctx, "/bin/sh", "set -e\n"+links, nil, io.Discard); err != nil || code != 0 {
			return &BuildFailure{"CLIENT_ERROR", "the symbolic links of the source cannot be made"}
		}
	}
	env, err := r.variables(ctx)
	if err != nil {
		return err
	}
	for _, notice := range slices.Concat(r.job.notices, r.job.spec.notices) {
		r.log("%s", notice)
	}
	// The first script starts the shell that the commands of version 0.2 share,
	// and stores its environment.
	code, err := r.host.Run(ctx, r.job.spec.shell, "cd "+cbSourceDir+" && export PWD && export -p >|"+cbStateFile+"\n", env, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return &BuildFailure{"CLIENT_ERROR", "the shell " + r.job.spec.shell + " of the image " + r.job.image + " does not work"}
	}
	return nil
}

func cbSourceTree(data []byte, buildspec string) ([]BuildFile, string, error) {
	_, spec, err := cbUnpack(data, buildspec, cbMaxContainerSpec, cbSourceLimits{MaxBuildObjectBytes, cbMaxArtifacts, 1 << 16})
	if err != nil {
		return nil, "", err
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, "", err
	}
	var files []BuildFile
	for _, f := range archive.File {
		file := BuildFile{Path: cbSourceDir + "/" + strings.TrimSuffix(f.Name, "/"), Mode: int64(f.Mode().Perm()), Directory: f.FileInfo().IsDir()}
		if file.Directory {
			file.Mode |= 0o700
		} else {
			// cbUnpack has bounded the archive and checked each member.
			file.Mode |= 0o600
			content, err := f.Open()
			if err != nil {
				return nil, "", err
			}
			file.Data, err = io.ReadAll(content)
			if err := errors.Join(err, content.Close()); err != nil {
				return nil, "", err
			}
		}
		files = append(files, file)
	}
	return files, spec, nil
}

// variables joins the environment in the documented order of precedence: the
// request, then the project, then the buildspec.
func (r *cbContainerRun) variables(ctx context.Context) (map[string]string, error) {
	spec := r.job.spec
	effective := map[string]cbVariable{}
	for _, group := range []struct {
		kind   string
		values map[string]string
	}{{"PLAINTEXT", spec.variables}, {"PARAMETER_STORE", spec.parameters}, {"SECRETS_MANAGER", spec.secrets}} {
		for name, value := range group.values {
			effective[name] = cbVariable{name, value, group.kind}
		}
	}
	for _, v := range r.job.variables {
		effective[v.name] = v
	}
	env := maps.Clone(r.env)
	if env == nil {
		env = map[string]string{}
	}
	if pipeline := r.job.pipeline; pipeline != nil {
		env["CODEBUILD_INITIATOR"] = pipeline.initiator()
		if pipeline.revision != "" {
			env["CODEBUILD_RESOLVED_SOURCE_VERSION"] = pipeline.revision
		}
	}
	secret := map[string]bool{}
	// A value that another one overrides is not read, so it cannot fail.
	for _, name := range slices.Sorted(maps.Keys(effective)) {
		v := effective[name]
		value, err := v.value, error(nil)
		switch v.kind {
		case "", "PLAINTEXT":
		case "PARAMETER_STORE":
			value, err = r.host.Parameter(ctx, v.value)
		case "SECRETS_MANAGER":
			value, err = r.secret(ctx, v.value)
		default:
			err = &BuildFailure{"CLIENT_ERROR", "the variable " + name + " has the unknown type " + v.kind}
		}
		if err != nil {
			return nil, err
		}
		if secret[name] = v.kind == "PARAMETER_STORE" || v.kind == "SECRETS_MANAGER"; secret[name] {
			r.host.Hide(value)
		}
		env[name] = value
	}
	for _, name := range spec.exported {
		if secret[name] {
			return nil, &BuildFailure{"CLIENT_ERROR", "env/exported-variables cannot export the secret " + name}
		}
	}
	for name, value := range map[string]string{
		"CODEBUILD_BUILD_ID": r.id, "CODEBUILD_BUILD_ARN": r.arn, "CODEBUILD_BUILD_NUMBER": strconv.FormatInt(r.number, 10),
		"CODEBUILD_BUILD_IMAGE": r.job.image, "CODEBUILD_PROJECT_ARN": r.projectARN, "CODEBUILD_LOG_PATH": r.logStream,
		"CODEBUILD_START_TIME": strconv.FormatInt(r.start, 10), "CODEBUILD_SRC_DIR": cbSourceDir, "CODEBUILD_KMS_KEY_ID": r.encryptionKey,
		"CODEBUILD_BUILD_SUCCEEDING": "1", "CI": "true",
	} {
		if value != "" {
			env[name] = value
		}
	}
	return env, nil
}

// secret resolves <secret-id>:<json-key>:<version-stage>:<version-id>.
func (r *cbContainerRun) secret(ctx context.Context, reference string) (string, error) {
	parts, id := strings.Split(reference, ":"), 1
	if parts[0] == "arn" {
		id = 7
	}
	if len(parts) < id || len(parts) > id+3 || parts[0] == "" {
		return "", &BuildFailure{"CLIENT_ERROR", "the Secrets Manager reference must be <secret-id>:<json-key>:<version-stage>:<version-id>"}
	}
	options := append(parts[id:len(parts):len(parts)], "", "", "")
	name := strings.Join(parts[:id], ":")
	text, err := r.host.Secret(ctx, name, options[1], options[2])
	if err != nil || options[0] == "" {
		return text, err
	}
	var fields map[string]any
	if json.Unmarshal([]byte(text), &fields) != nil || fields[options[0]] == nil {
		return "", &BuildFailure{"CLIENT_ERROR", "the secret " + name + " has no JSON key " + options[0]}
	}
	if value, ok := fields[options[0]].(string); ok {
		return value, nil
	}
	value, err := json.Marshal(fields[options[0]])
	return string(value), err
}

// commands runs the commands of one phase until one fails, and then its
// finally block.
func (r *cbContainerRun) commands(ctx context.Context, phase cbSpecPhase) error {
	var failure error
	for _, block := range [][]string{phase.commands, phase.finally} {
		for _, command := range block {
			if ctx.Err() != nil {
				return failure
			}
			r.log("Running command %s", command)
			code, err := r.host.Run(ctx, r.job.spec.shell, cbCommandScript(command, !r.failed && failure == nil), nil, nil)
			if err == nil && code != 0 {
				err = &BuildFailure{"COMMAND_EXECUTION_ERROR", "Error while executing command: " + command + ". Reason: exit status " + strconv.Itoa(code)}
			}
			if err != nil {
				r.log("Command did not exit successfully %s exit status %d", command, code)
				if failure == nil {
					failure = err
				}
				break
			}
		}
	}
	return failure
}

// cbCommandScript runs one command in the shell that the commands share. A
// command can end that shell, for example with exit, or by a failure after
// set -e. The next command then gets a new one, which continues with the
// stored state. The state is kept on every way out, so a failed command still
// leaves the variables it set. A command may set an EXIT trap of its own, which
// then runs at the end of the shell, after the state is kept. __build_status
// tells the agent the status of the command, and is no variable of the build.
func cbCommandScript(command string, succeeding bool) string {
	flag := "0"
	if succeeding {
		flag = "1"
	}
	return `command -v __build_state >/dev/null || {
exec 2>&1
__build_state() { export PWD; { export -p; set +o; } >|` + cbStateFile + `; }
__build_exit() { set -- "$?"; __build_state; if (exit "$1"); then . ` + cbTrapFile + `; else . ` + cbTrapFile + `; fi; }
__build_end() {
__build_state
{ printf 'set -- "$1" '; trap; } >|` + cbTrapsFile + `; . ` + cbTrapsFile + `
[ "${5-} ${4-}" = "EXIT __build_exit" ] || { [ "${5-}" = EXIT ] || set -- "$1"; printf '%s\n' "${4-}" >|` + cbTrapFile + `; trap __build_exit EXIT; }
set +a
__build_status=$1
}
. ` + cbStateFile + `
cd "$PWD" || exit
: >|` + cbTrapFile + `
trap __build_exit EXIT
}
set -a
CODEBUILD_BUILD_SUCCEEDING=` + flag + "\n" + command + "\n\n{ __build_end \"$?\"; } 2>/dev/null\n"
}

// evaluate returns the text that a shell word expands to. The options that a
// command set do not matter for it.
func (r *cbContainerRun) evaluate(ctx context.Context, word string) (string, error) {
	var out bytes.Buffer
	code, err := r.host.Run(ctx, r.job.spec.shell, ". "+cbStateFile+"\nset +eux\ncd \"$PWD\" || exit\nprintf %s \""+word+"\"\n", nil, &out)
	if err == nil && code != 0 {
		err = errors.New("the shell cannot evaluate " + strconv.Quote(word))
	}
	return out.String(), err
}

// export reads the exported variables after the last command.
func (r *cbContainerRun) export(ctx context.Context) error {
	for _, name := range r.job.spec.exported {
		value, err := r.evaluate(ctx, "${"+name+"-}")
		if err != nil {
			return err
		}
		r.state.Exported = append(r.state.Exported, map[string]any{"name": name, "value": value})
	}
	return nil
}

// upload stores the artifacts that the buildspec names in Amazon S3.
func (r *cbContainerRun) upload(ctx context.Context) error {
	target, spec, pipeline := r.job.artifacts, r.job.spec.artifacts, r.job.pipeline
	if target == nil && (pipeline == nil || pipeline.output == "") {
		return nil
	}
	if spec == nil && pipeline != nil {
		return &BuildFailure{"CLIENT_ERROR", "the action has an output artifact, and the buildspec names no artifacts"}
	}
	if spec == nil {
		return &BuildFailure{"CLIENT_ERROR", "the project stores artifacts, and the buildspec names none"}
	}
	name := dataText(target["name"])
	if target["overrideArtifactName"] == true && spec.name != "" {
		var err error
		if name, err = r.evaluate(ctx, strings.ReplaceAll(spec.name, `"`, `\"`)); err != nil {
			return err
		}
	}
	if name == "" {
		name = r.project
	}
	files, err := r.collect(ctx, spec)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return &BuildFailure{"CLIENT_ERROR", "no matching artifact paths found"}
	}
	if pipeline != nil {
		return r.pack(ctx, files, pipeline.bucket, pipeline.output)
	}
	var place []string
	_, uuid, _ := strings.Cut(r.id, ":")
	if dataText(target["namespaceType"]) != "BUILD_ID" {
		uuid = ""
	}
	for _, part := range []string{dataText(target["path"]), uuid, name} {
		if part = strings.Trim(part, "/"); part != "" {
			place = append(place, part)
		}
	}
	key, bucket := strings.Join(place, "/"), dataText(target["location"])
	if dataText(target["packaging"]) != "ZIP" {
		r.state.Artifacts = map[string]any{"location": "arn:aws:s3:::" + bucket + "/" + key}
		metadata := map[string]string{"codebuild-buildarn": r.arn}
		for _, file := range files {
			if err := r.host.Store(ctx, bucket, strings.TrimPrefix(key+"/"+file.Path, "/"), file.Data, metadata); err != nil {
				return err
			}
		}
		return nil
	}
	return r.pack(ctx, files, bucket, key)
}

// pack stores the artifacts as one ZIP archive.
func (r *cbContainerRun) pack(ctx context.Context, files []BuildFile, bucket, key string) error {
	r.state.Artifacts = map[string]any{"location": "arn:aws:s3:::" + bucket + "/" + key}
	metadata := map[string]string{"codebuild-buildarn": r.arn}
	archive, err := cbArchive(files)
	if err != nil {
		return err
	}
	sha, sum := sha256.Sum256(archive), md5.Sum(archive)
	r.state.Artifacts["sha256sum"], r.state.Artifacts["md5sum"] = hex.EncodeToString(sha[:]), hex.EncodeToString(sum[:])
	metadata["codebuild-content-sha256"], metadata["codebuild-content-md5"] = hex.EncodeToString(sha[:]), hex.EncodeToString(sum[:])
	return r.host.Store(ctx, bucket, key, archive, metadata)
}

func cbArchive(files []BuildFile) ([]byte, error) {
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, file := range files {
		header := &zip.FileHeader{Name: file.Path, Method: zip.Deflate}
		header.SetMode(fs.FileMode(file.Mode & 0o777))
		member, err := w.CreateHeader(header)
		if err != nil {
			return nil, err
		}
		if _, err := member.Write(file.Data); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if out.Len() > MaxBuildObjectBytes {
		return nil, &BuildFailure{"CLIENT_ERROR", "the artifact is larger than the simulator limit of 256 MiB"}
	}
	return out.Bytes(), nil
}

// collect reads the regular files that the artifact locations select.
func (r *cbContainerRun) collect(ctx context.Context, spec *cbSpecArtifacts) ([]BuildFile, error) {
	patterns := func(locations []string) (out []*regexp.Regexp) {
		for _, location := range locations {
			out = append(out, cbArtifactPattern(location))
		}
		return out
	}
	matches := func(list []*regexp.Regexp, name string) bool {
		return slices.ContainsFunc(list, func(p *regexp.Regexp) bool { return p.MatchString(name) })
	}
	selected, excluded := patterns(spec.files), patterns(spec.exclude)
	base := path.Clean(spec.base)
	depth, top := strings.Count(base, "/")+1, cbArtifactPattern(base)
	if base == "." {
		depth = 0
	}
	tooLarge := &BuildFailure{"CLIENT_ERROR", "the artifacts are larger than the simulator limits of 256 MiB for a file and 1 GiB together"}
	contents, held := map[string][]byte{}, 0
	// members visits the files of the container. want tells if it needs the
	// content of a regular one.
	members := func(want func(name string, header *tar.Header) (bool, error)) error {
		stream, err := r.host.Files(ctx, cbSourceDir)
		if err != nil {
			return err
		}
		defer stream.Close()
		for archive := tar.NewReader(stream); ; {
			header, err := archive.Next()
			if err == io.EOF {
				// An engine that fails may still have written a whole archive.
				return stream.Close()
			}
			if err != nil {
				return errors.New("cannot read the files of the build container")
			}
			name := path.Clean(header.Name)
			if needed, err := want(name, header); err != nil {
				return err
			} else if !needed {
				continue
			}
			data, err := io.ReadAll(io.LimitReader(archive, MaxBuildObjectBytes+1))
			if err != nil {
				return err
			}
			if held += len(data); len(data) > MaxBuildObjectBytes || held > cbMaxArtifacts {
				return tooLarge
			}
			contents[name] = data
		}
	}
	var files []BuildFile
	var origins []string // of the content of each file
	seen := map[string]bool{}
	err := members(func(origin string, header *tar.Header) (bool, error) {
		name := origin
		if parts := strings.SplitN(name, "/", depth+1); depth > 0 {
			if len(parts) <= depth || !top.MatchString(strings.Join(parts[:depth], "/")) {
				return false, nil
			}
			name = parts[depth]
		}
		// The archive has a file with two names once. The second name is a link.
		link := header.Typeflag == tar.TypeLink
		if header.Typeflag != tar.TypeReg && !link || !matches(selected, name) || matches(excluded, name) {
			return false, nil
		}
		if spec.discard {
			name = path.Base(name)
		}
		if seen[name] {
			return false, &BuildFailure{"CLIENT_ERROR", "two artifacts have the name " + name}
		}
		seen[name] = true
		if link {
			origin = path.Clean(header.Linkname)
		}
		files, origins = append(files, BuildFile{Path: name, Mode: header.Mode}), append(origins, origin)
		return !link, nil
	})
	if err != nil {
		return nil, err
	}
	// The first name of a file may be no artifact. Then its content is still missing.
	missing := map[string]bool{}
	for _, origin := range origins {
		if _, found := contents[origin]; !found {
			missing[origin] = true
		}
	}
	if len(missing) != 0 {
		if err := members(func(name string, header *tar.Header) (bool, error) {
			return missing[name] && header.Typeflag == tar.TypeReg, nil
		}); err != nil {
			return nil, err
		}
	}
	total, kept := 0, files[:0]
	for i, file := range files {
		data, found := contents[origins[i]]
		if !found {
			continue // The link leads to no regular file.
		}
		if total += len(data); total > cbMaxArtifacts {
			return nil, tooLarge
		}
		file.Data = data
		kept = append(kept, file)
	}
	return kept, nil
}
