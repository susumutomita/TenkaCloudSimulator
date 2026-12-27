package catalog

import (
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The buildspec of a build that runs in a container. The container's shell
// interprets the commands. A key whose effect the simulator cannot give is
// refused, so that no build silently differs from its buildspec.

// cbMaxContainerSpec bounds a buildspec of a container build, in bytes.
const cbMaxContainerSpec = 256 << 10

type cbSpecPhase struct {
	commands, finally []string
	// onFailure is ABORT, CONTINUE or empty for the documented transitions.
	onFailure string
}

type cbSpecArtifacts struct {
	files, exclude []string
	base, name     string
	discard        bool
}

type cbBuildspec struct {
	shell                          string
	variables, parameters, secrets map[string]string
	exported                       []string
	phases                         [4]cbSpecPhase
	artifacts                      *cbSpecArtifacts
	// notices are lines for the build log about settings with no effect here.
	notices []string
}

type cbSpecField struct {
	key   string
	value *yaml.Node
}

func cbSpecFields(node *yaml.Node, what string) ([]cbSpecField, error) {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil, nil
	}
	keys, err := cbMapping(node, what)
	if err != nil {
		return nil, err
	}
	fields := make([]cbSpecField, len(keys))
	for i, key := range keys {
		fields[i] = cbSpecField{key, node.Content[2*i+1]}
	}
	return fields, nil
}

func cbSpecText(node *yaml.Node, what string) (string, error) {
	if node.Kind != yaml.ScalarNode || node.Tag == "!!null" || strings.ContainsRune(node.Value, 0) {
		return "", errors.New(what + " must be text")
	}
	return node.Value, nil
}

// cbSpecLines reads a sequence of scalars, or one scalar.
func cbSpecLines(node *yaml.Node, what string) ([]string, error) {
	if node.Kind == yaml.ScalarNode {
		if node.Tag == "!!null" {
			return nil, nil
		}
		line, err := cbSpecText(node, what)
		return []string{line}, err
	}
	if node.Kind != yaml.SequenceNode {
		return nil, errors.New(what + " must be a list of text")
	}
	lines := make([]string, len(node.Content))
	for i, item := range node.Content {
		line, err := cbSpecText(item, what)
		if err != nil {
			return nil, err
		}
		lines[i] = line
	}
	return lines, nil
}

func cbSpecFlag(node *yaml.Node, what string) (bool, error) {
	switch strings.ToLower(node.Value) {
	case "yes", "true":
		return true, nil
	case "no", "false":
		return false, nil
	}
	return false, errors.New(what + " must be yes or no")
}

func cbContainerSpec(text string) (*cbBuildspec, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("the build needs a buildspec")
	}
	if len(text) > cbMaxContainerSpec {
		return nil, errors.New("the buildspec is longer than the simulator limit of " + strconv.Itoa(cbMaxContainerSpec) + " bytes")
	}
	decoder := yaml.NewDecoder(strings.NewReader(text))
	var document, second yaml.Node
	if err := decoder.Decode(&document); err != nil || len(document.Content) != 1 {
		return nil, errors.New("the buildspec is not a YAML buildspec")
	}
	if err := decoder.Decode(&second); !errors.Is(err, io.EOF) {
		return nil, errors.New("the buildspec must be one YAML document")
	}
	root, err := cbSpecFields(document.Content[0], "the buildspec")
	if err != nil {
		return nil, err
	}
	spec := &cbBuildspec{shell: "/bin/sh"}
	version, phases := false, false
	for _, field := range root {
		switch field.key {
		case "version":
			if field.value.Value != "0.2" {
				return nil, errors.New("the buildspec version must be 0.2")
			}
			version = true
		case "env":
			err = spec.readEnv(field.value)
		case "phases":
			err, phases = spec.readPhases(field.value), true
		case "artifacts":
			err = spec.readArtifacts(field.value)
		case "cache":
			err = checkCache(field.value)
		default:
			err = errors.New("the buildspec key " + strconv.Quote(field.key) + " is not supported by a container build")
		}
		if err != nil {
			return nil, err
		}
	}
	if !version || !phases {
		return nil, errors.New("the buildspec needs version and phases")
	}
	// The variables of the project and the request decide which one is a secret.
	for _, name := range spec.exported {
		if !cbEnvName.MatchString(name) || strings.HasPrefix(name, "AWS_") {
			return nil, errors.New("env/exported-variables cannot export " + strconv.Quote(name))
		}
	}
	return spec, nil
}

// checkCache accepts the documented keys. The project decides if there is a
// cache, and its notice says that no build has one here.
// https://docs.aws.amazon.com/codebuild/latest/userguide/build-spec-ref.html
func checkCache(node *yaml.Node) error {
	fields, err := cbSpecFields(node, "cache")
	if err != nil {
		return err
	}
	for _, field := range fields {
		what := "cache/" + field.key
		switch field.key {
		case "key", "fallback-keys", "action", "paths":
			_, err = cbSpecLines(field.value, what)
		default:
			err = errors.New(what + " is not a key of the buildspec reference")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (spec *cbBuildspec) readEnv(node *yaml.Node) error {
	fields, err := cbSpecFields(node, "env")
	if err != nil {
		return err
	}
	for _, field := range fields {
		what := "env/" + field.key
		switch field.key {
		case "shell":
			switch field.value.Value {
			case "bash", "/bin/bash", "/bin/sh":
				spec.shell = field.value.Value
			case "sh":
			default:
				return errors.New("env/shell must be bash or /bin/sh")
			}
		case "variables", "parameter-store", "secrets-manager":
			entries, err := cbSpecFields(field.value, what)
			if err != nil {
				return err
			}
			values := make(map[string]string, len(entries))
			for _, entry := range entries {
				if values[entry.key], err = cbSpecText(entry.value, what+"/"+entry.key); err != nil {
					return err
				}
				if !cbEnvName.MatchString(entry.key) {
					return errors.New(what + " holds the invalid variable name " + strconv.Quote(entry.key))
				}
			}
			switch field.key {
			case "variables":
				spec.variables = values
			case "parameter-store":
				spec.parameters = values
			default:
				spec.secrets = values
			}
		case "exported-variables":
			if spec.exported, err = cbSpecLines(field.value, what); err != nil {
				return err
			}
		case "git-credential-helper":
			used, err := cbSpecFlag(field.value, what)
			if err != nil {
				return err
			}
			if used {
				spec.notices = append(spec.notices, "env/git-credential-helper has no effect, because the simulator holds no source credentials")
			}
		default:
			return errors.New(what + " is not supported by a container build")
		}
	}
	return nil
}

func (spec *cbBuildspec) readPhases(node *yaml.Node) error {
	names, err := cbSpecFields(node, "phases")
	if err != nil {
		return err
	}
	for _, name := range names {
		index := slices.Index(cbBuildspecPhases[:], name.key)
		if index < 0 {
			return errors.New("the buildspec phase " + strconv.Quote(name.key) + " is not a build phase")
		}
		phase := &spec.phases[index]
		fields, err := cbSpecFields(name.value, "phases/"+name.key)
		if err != nil {
			return err
		}
		for _, field := range fields {
			what := "phases/" + name.key + "/" + field.key
			switch {
			case field.key == "commands":
				phase.commands, err = cbSpecLines(field.value, what)
			case field.key == "finally":
				phase.finally, err = cbSpecLines(field.value, what)
			case field.key == "on-failure" && (field.value.Value == "ABORT" || field.value.Value == "CONTINUE"):
				phase.onFailure = field.value.Value
			case field.key == "runtime-versions" && index == 0:
				spec.notices = append(spec.notices, "phases/install/runtime-versions selects nothing, the runtimes are those of the local image")
			default:
				err = errors.New(what + " is not supported by a container build")
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (spec *cbBuildspec) readArtifacts(node *yaml.Node) error {
	fields, err := cbSpecFields(node, "artifacts")
	if err != nil {
		return err
	}
	artifacts := &cbSpecArtifacts{}
	for _, field := range fields {
		what := "artifacts/" + field.key
		switch field.key {
		case "files":
			artifacts.files, err = cbSpecLines(field.value, what)
		case "exclude-paths":
			artifacts.exclude, err = cbSpecLines(field.value, what)
		case "base-directory":
			artifacts.base, err = cbSpecText(field.value, what)
		case "name":
			artifacts.name, err = cbSpecText(field.value, what)
		case "discard-paths":
			artifacts.discard, err = cbSpecFlag(field.value, what)
		default:
			err = errors.New(what + " is not supported by a container build")
		}
		if err != nil {
			return err
		}
	}
	if len(artifacts.files) == 0 {
		return errors.New("artifacts/files names no file")
	}
	spec.artifacts = artifacts
	return nil
}

// cbArtifactPattern translates an artifact location. One asterisk stays in a
// directory and two cross directories.
func cbArtifactPattern(pattern string) *regexp.Regexp {
	pattern = strings.TrimPrefix(pattern, "./")
	var out strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch {
		case strings.HasPrefix(pattern[i:], "**/"):
			out.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(pattern[i:], "**"):
			out.WriteString(".*")
			i++
		case pattern[i] == '*':
			out.WriteString("[^/]*")
		default:
			out.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	return regexp.MustCompile("(?s)^" + out.String() + "$")
}
