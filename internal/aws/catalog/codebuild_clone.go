package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// cbCloneReference is the artifact of a source action whose format is a full
// clone. AWS documents a JSON file that only CodeBuild reads, not its members.
type cbCloneReference struct {
	Connection string `json:"ConnectionArn"`
	Repository string `json:"FullRepositoryId"`
	Branch     string `json:"BranchName"`
	Commit     string `json:"CommitId"`
}

func cbReferenceOf(data []byte) *cbCloneReference {
	if len(data) > 64<<10 || !bytes.HasPrefix(data, []byte("{")) {
		return nil
	}
	reference := &cbCloneReference{}
	if json.Unmarshal(data, reference) != nil || reference.Connection == "" || reference.Commit == "" {
		return nil
	}
	return reference
}

func cbQuote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// clone reads the repository of a reference as the service role of the build.
func (r *cbContainerRun) clone(ctx context.Context, reference *cbCloneReference) ([]BuildFile, string, error) {
	connector, ok := r.host.(BuildConnector)
	if !ok || r.q.e.cfg.Repositories == nil {
		return nil, "", errors.New("the simulator was started without --code-connection")
	}
	var refusal error
	for _, action := range cpUseActions(reference.Connection) {
		if refusal = connector.Allows(ctx, action, reference.Connection); refusal == nil {
			break
		}
	}
	if refusal != nil {
		return nil, "", refusal
	}
	connection, reason, err := cpConnection(r.q.e.store.db, reference.Connection)
	if err != nil {
		return nil, "", err
	}
	if reason != "" {
		return nil, "", errors.New(reason)
	}
	files, err := r.q.e.cfg.Repositories.Clone(ctx, connection.Name, reference.Repository, reference.Commit)
	if err != nil {
		return nil, "", err
	}
	spec := r.job.buildspec
	if name := spec; !strings.ContainsAny(name, "\r\n") {
		if name == "" {
			name = "buildspec.yml"
		}
		i := slices.IndexFunc(files, func(f BuildFile) bool { return f.Path == name && !f.Directory && f.Link == "" })
		if !fs.ValidPath(name) || i < 0 {
			return nil, "", &BuildFailure{"YAML_FILE_ERROR", "the source has no buildspec " + name}
		}
		spec = string(files[i].Data)
	}
	for i := range files {
		files[i].Path = path.Join(cbSourceDir, files[i].Path)
	}
	return files, spec, nil
}
