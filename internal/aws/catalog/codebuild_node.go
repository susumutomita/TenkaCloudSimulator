package catalog

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// BuildJob contains only the admitted job's own state. A nested build
// shares request context with its parent, never the parent's phase plan.
type BuildJob struct {
	Archive    []byte
	HasInstall bool
	Session    BuildSession
}

// Only the isolated worker may interpret the validated archive.
type BuildRunner func(context.Context, BuildJob) (int, error)

const cbWorkerFailure = "Isolated CodeBuild worker unavailable or timed out"
const MaxBuildJobBytes = 80 << 20

// The worker uses a distinct failure reply for a shell that never reached
// the build phase. A missing phase signal cannot turn a failure into success.
var ErrBuildInstall = errors.New("CodeBuild install command failed")

type cbNodeJob struct {
	install  []string
	source   []byte
	commands []string
	env      map[string]string
}

// Accept exactly the supported shape, independent of YAML mapping order.
// cbSourceBuildspec has already checked the document count and size.
func cbFields(n *yaml.Node, names ...string) map[string]*yaml.Node {
	if n == nil {
		return nil
	}
	keys, err := cbMapping(n, "buildspec")
	if err != nil || len(keys) != len(names) {
		return nil
	}
	fields := make(map[string]*yaml.Node, len(keys))
	for i, key := range keys {
		if !slices.Contains(names, key) {
			return nil
		}
		fields[key] = n.Content[2*i+1]
	}
	return fields
}

func cbNodeCommands(text string) (installCommands, buildCommands []string) {
	var doc yaml.Node
	if yaml.Unmarshal([]byte(text), &doc) != nil || len(doc.Content) != 1 {
		return nil, nil
	}
	root := cbFields(doc.Content[0], "version", "phases")
	phases := cbFields(root["phases"], "install", "build")
	install := cbFields(phases["install"], "runtime-versions")
	if install == nil {
		install = cbFields(phases["install"], "runtime-versions", "commands")
		installCommands = cbNodeLines(install["commands"])
		if len(installCommands) == 0 {
			return nil, nil
		}
	}
	node := cbFields(install["runtime-versions"], "nodejs")["nodejs"]
	commands := cbFields(phases["build"], "commands")["commands"]
	scalar := func(n *yaml.Node, v string) bool {
		return n != nil && n.Kind == yaml.ScalarNode && n.Anchor == "" && n.Value == v
	}
	if !scalar(root["version"], "0.2") || !scalar(node, "24") {
		return nil, nil
	}
	return installCommands, cbNodeLines(commands)
}

func cbNodeLines(commands *yaml.Node) []string {
	if commands == nil || commands.Kind != yaml.SequenceNode || commands.Anchor != "" || len(commands.Content) > cbMaxCommands {
		return nil
	}
	var lines []string
	for _, n := range commands.Content {
		if n.Kind != yaml.ScalarNode || n.Tag != "!!str" || n.Anchor != "" || strings.TrimSpace(n.Value) == "" || strings.ContainsRune(n.Value, 0) {
			return nil
		}
		lines = append(lines, n.Value)
	}
	return lines
}

var cbEnvName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)
var cbAccountID = regexp.MustCompile(`^[0-9]{12}$`)
var cbHistoryID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

// BuildApplicationVariable restricts the operator's selection to individual
// application variables. There is no wildcard or automatic export of inputs.
func BuildApplicationVariable(name string) bool {
	return cbEnvName.MatchString(name) && !strings.HasPrefix(name, "AWS_") &&
		!strings.HasPrefix(name, "CODEBUILD_") && !strings.HasPrefix(name, "LD_") &&
		!slices.Contains([]string{"PATH", "HOME", "TMPDIR", "SHELL", "ENV", "BASH_ENV", "NODE_OPTIONS", "IFS"}, name)
}

// Only admitted, validated PLAINTEXT overrides may affect the build copy.
// Leave the original project and every unselected override untouched.
func (q *request) cbRecordIdentifiers(snapshot map[string]any) error {
	if len(q.e.cfg.BuildHistoryEnv) == 0 {
		return nil
	}
	environment := maps.Clone(snapshot["environment"].(map[string]any))
	base, _ := environment["environmentVariables"].([]any)
	fields := slices.Clone(base)
	overrides, _ := q.input["environmentVariablesOverride"].([]any)
	for _, raw := range overrides {
		v := raw.(map[string]any)
		name := dataText(v["name"])
		if !q.e.cfg.BuildHistoryEnv[name] {
			continue
		}
		value := dataText(v["value"])
		if !cbHistoryID.MatchString(value) {
			return cbInvalid("Selected history fields must be 1 to 128 characters using only letters, digits, dot, dash or underscore.")
		}
		field := map[string]any{"name": name, "value": value, "type": "PLAINTEXT"}
		i := slices.IndexFunc(fields, func(f any) bool { return f.(map[string]any)["name"] == name })
		if i >= 0 {
			fields[i] = field
		} else {
			fields = append(fields, field)
		}
	}
	if len(fields) > 0 {
		environment["environmentVariables"] = fields
		snapshot["environment"] = environment
	}
	return nil
}

// Build metadata is not an SDK configuration channel. Region declarations
// must agree with the runtime. An account number is plain build input and
// never selects the identity used for the S3 read.
func cbWorkerVariable(name, value, region string) bool {
	switch name {
	case "AWS_REGION", "AWS_DEFAULT_REGION":
		return value == region
	case "AWS_ACCOUNT_ID":
		return cbAccountID.MatchString(value)
	default:
		return BuildApplicationVariable(name)
	}
}

func (q *request) cbNodeBuild(data []byte, spec string, snapshot map[string]any) (*cbNodeJob, error) {
	environment, _ := snapshot["environment"].(map[string]any)
	if environment["privilegedMode"] == true || environment["type"] != "LINUX_CONTAINER" || environment["image"] != "aws/codebuild/standard:7.0" {
		return nil, cbInvalid("The isolated worker requires the unprivileged standard:7.0 Linux profile.")
	}
	install, commands := cbNodeCommands(spec)
	if len(commands) == 0 {
		return nil, cbInvalid("The worker supports only version 0.2, install.runtime-versions.nodejs 24, optional install.commands and build.commands.")
	}
	env := map[string]string{}
	total := 0
	for _, raw := range []any{environment["environmentVariables"], q.input["environmentVariablesOverride"]} {
		if raw == nil {
			continue
		}
		variables, ok := raw.([]any)
		if !ok || len(variables) > 128 {
			return nil, cbInvalid("Invalid worker environment variables.")
		}
		seen := map[string]bool{}
		for _, item := range variables {
			v, _ := item.(map[string]any)
			name := dataText(v["name"])
			value, ok := v["value"].(string)
			total += len(name) + len(value)
			if !ok || seen[name] || total > 65536 || cbControl(value, false) ||
				(v["type"] != nil && v["type"] != "PLAINTEXT") || !cbWorkerVariable(name, value, q.region) {
				return nil, cbInvalid("Invalid, reserved or unsupported worker environment variable.")
			}
			seen[name] = true
			env[name] = value
		}
	}
	if err := q.cbRecordIdentifiers(snapshot); err != nil {
		return nil, err
	}
	return &cbNodeJob{source: data, install: install, commands: commands, env: env}, nil
}

func (job *cbNodeJob) archive(region, arn string, b *cbBuild) ([]byte, error) {
	env := maps.Clone(job.env)
	env["AWS_REGION"] = region
	env["AWS_DEFAULT_REGION"] = region
	env["AWS_EC2_METADATA_DISABLED"] = "true"
	env["CODEBUILD_BUILD_ID"] = b.id
	env["CODEBUILD_BUILD_ARN"] = arn
	env["CODEBUILD_BUILD_NUMBER"] = strconv.FormatInt(b.number, 10)
	env["CODEBUILD_SRC_DIR"] = "/job/src"
	var script strings.Builder
	script.WriteString("set -e\n")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		script.WriteString("export " + k + "='" + strings.ReplaceAll(env[k], "'", "'\"'\"'") + "'\n")
	}
	if len(job.install) != 0 {
		script.WriteString(strings.Join(job.install, "\n") + "\n")
		script.WriteString(": > /job/build.ready\n")
	}
	script.WriteString(strings.Join(job.commands, "\n") + "\n")
	// cbUnpack validated these exact immutable bytes including path conflicts,
	// entry types, CRCs and expansion bounds. Keep explicit empty directories.
	source, err := zip.NewReader(bytes.NewReader(job.source), int64(len(job.source)))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if err := w.WriteHeader(&tar.Header{Name: "build.sh", Size: int64(script.Len()), Mode: 0600}); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, script.String()); err != nil {
		return nil, err
	}
	for _, f := range source.File {
		if f.FileInfo().IsDir() {
			name := "src/" + strings.TrimSuffix(f.Name, "/") + "/"
			if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0700}); err != nil {
				return nil, err
			}
			if buf.Len() > MaxBuildJobBytes {
				return nil, cbInvalid("Worker archive too large.")
			}
			continue
		}
		size := int64(f.UncompressedSize64)
		if err := w.WriteHeader(&tar.Header{Name: "src/" + f.Name, Size: size, Mode: 0600}); err != nil {
			return nil, err
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(w, io.LimitReader(r, size+1))
		closeErr := r.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if buf.Len() > MaxBuildJobBytes {
			return nil, cbInvalid("Worker archive too large.")
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > MaxBuildJobBytes {
		return nil, cbInvalid("Worker archive too large.")
	}
	return buf.Bytes(), nil
}

// The admission row initially expires as a failed build. A late result cannot
// reverse a StopBuild, resurrect a timed-out build or replay a worker request.
func (q *request) cbExecute(ctx context.Context, b *cbBuild, job *cbNodeJob) error {
	failure := cbWorkerFailure
	phase := 2
	data, err := job.archive(q.region, q.cbBuildARN(b.id), b)
	if err == nil && q.now().UnixMilli() < b.end {
		status, err := q.e.cfg.BuildRunner(ctx, BuildJob{Archive: data, HasInstall: len(job.install) != 0, Session: q.cbSession(b.id)})
		if errors.Is(err, ErrBuildInstall) && len(job.install) != 0 && status > 0 && status <= 255 {
			phase = 0
			failure = "exit " + strconv.Itoa(status)
		} else if err == nil && status >= 0 && status <= 255 {
			failure = ""
			if status != 0 {
				failure = "exit " + strconv.Itoa(status)
			}
		}
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	writer := &request{ctx: finish, e: q.e}
	var terminal string
	err = writer.cbWrite(func(tx *sql.Tx) error {
		now := q.now().UnixMilli()
		plan := cbPlan{}
		plan[phase] = cbPhase{Seconds: max(0, (now-b.start)/1000), Failed: failure}
		encoded, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		end := cbNaturalEnd(b.start, plan, b.timeout)
		result, err := tx.ExecContext(finish, "UPDATE aws_codebuild_builds SET plan=?, end_ms=? WHERE region=? AND id=? AND end_ms=? AND end_ms>? AND stop_ms IS NULL", string(encoded), end, q.region, b.id, b.end, now)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		current, err := cbFind(tx, q.region, b.id, now)
		if errors.Is(err, sql.ErrNoRows) {
			return cbNotFound("The build %s was deleted before the worker replied.", b.id)
		}
		if err == nil {
			*b = *current
			if changed == 1 {
				terminal = b.view(now).status
			}
		}
		return err
	})
	if err == nil && terminal != "" {
		q.cbTerminalLog(ctx, b, terminal)
	}
	return err
}
