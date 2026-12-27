package catalog

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// The assets of an agent space. The newest state of an asset is a row of
// aws_catalog_resources; every version has a row here, and a file belongs to
// the versions from first to last, so that a version which changes one file
// copies no other. Files with the same content share it, so that a change of
// the metadata copies nothing. body is the last column, because SQLite reads
// through it to reach a later one. All of it goes with the row of the asset.
const daSchema = `
CREATE TABLE IF NOT EXISTS aws_devops_agent_versions(
 asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 version INTEGER NOT NULL, metadata TEXT NOT NULL, created TEXT NOT NULL,
 PRIMARY KEY(asset, version));
CREATE TABLE IF NOT EXISTS aws_devops_agent_files(
 id INTEGER PRIMARY KEY,
 asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 path TEXT NOT NULL, first INTEGER NOT NULL, last INTEGER, text INTEGER NOT NULL,
 size INTEGER NOT NULL, digest TEXT NOT NULL,
 metadata TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_devops_agent_files_asset ON aws_devops_agent_files(asset, path);
CREATE TABLE IF NOT EXISTS aws_devops_agent_bodies(
 asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 digest TEXT NOT NULL, size INTEGER NOT NULL, body BLOB NOT NULL,
 PRIMARY KEY(asset, digest));` + daInvestigationSchema

const (
	// The user guide: "up to 1.5 MB of UTF-8 text", "up to 6 MB of
	// base64-encoded binary content", "at most 100 files" of an imported skill,
	// "must not exceed 25 KB", "100 KB" for a memory. The model writes the 6 MB
	// as 6291456 bytes.
	daAssetBytes  = 6 << 20
	daTextBytes   = 3 << 19
	daSkillFiles  = 100
	daGuideBytes  = 25 << 10
	daMemoryBytes = 100 << 10
	// "minimum 10 characters, maximum 50,000 characters" for a system prompt.
	daPromptMin, daPromptMax = 10, 50000
	// "Skills per custom agent".
	daAgentSkills = 200
	// Bounds of the simulator.
	daArchiveEntries = 2 * daSkillFiles // folders have entries too
	daAssetBody      = daAssetBytes/3*4 + maxRequestBytes
	daAssetLimit     = 2000
	daVersionLimit   = 50
	daStoredBytes    = 64 << 20
	daMetadataBytes  = 32 << 10
	daFileMetadata   = 4 << 10
	daFrontBytes     = 8 << 10
	daItemLimit      = 500
)

// daKey is a key of the metadata of an asset.
type daKey struct {
	required, many, number bool
	max                    int // characters of a text
	most                   int // values of a list, if fewer than daItemLimit
	form                   *regexp.Regexp
	values                 []string
	of                     string // the asset type that a value is the ID of
	preset                 any
	fixed                  bool // only CreateAsset sets it
}

type daType struct {
	says   string
	limit  int    // assets of the type in a space; of memories, in a store
	files  int    // files of one asset
	bytes  int    // of a file, which then has to be text
	unique string // the key that no two assets of the type share
	scoped bool   // agent_types tell which agents load the asset
	keys   map[string]daKey
}

var (
	daSlug      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	daSlugPath  = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*(/[a-z0-9]+(-[a-z0-9]+)*)*$`)
	daExtension = regexp.MustCompile(`^[^./\\\s]+$`)
	// The host has no @: credentials belong in credentials_secret_arn, and an
	// asset is shown to everyone who reads the space.
	daHTTP      = regexp.MustCompile(`^https?://[^\s/?#@\\]+([/?#]|$)`)
	daSecretARN = regexp.MustCompile(`^arn:[a-z-]+:secretsmanager:[a-z0-9-]+:[0-9]{12}:secret:\S+$`)

	daAgentTypes = []string{"GENERIC", "CHAT", "INCIDENT_TRIAGE", "INCIDENT_RCA", "INCIDENT_MITIGATION", "INCIDENT_UI", "PREVENTION", "CODE_CHANGE_RISK_ANALYSIS", "RELEASE_TESTING"}
	daAgents     = daKey{required: true, many: true, values: daAgentTypes}
	daSays       = daKey{max: 1024}
	daMustSay    = daKey{max: 1024, required: true}
)

// daTypes are the asset types of "Managing assets" with their metadata.
var daTypes = map[string]daType{
	"skill": {says: "Instructions and reference material that an agent loads when they are relevant.", limit: 200, files: daSkillFiles, scoped: true, keys: map[string]daKey{
		"name": {max: 64, form: daSlug, required: true}, "description": daMustSay, "agent_types": daAgents,
		"skill_type": {values: []string{"USER"}, preset: "USER"}, "status": {values: []string{"ACTIVE", "INACTIVE"}, preset: "ACTIVE"}, "enable_tools": {many: true, max: 256}}},
	"agents_md": {says: "Standing instructions for one agent type.", files: 1, bytes: daGuideBytes, unique: "agent_type", scoped: true, keys: map[string]daKey{
		"agent_type": {values: daAgentTypes, required: true}}},
	"attachment": {says: "A text or binary file that an agent can refer to.", files: 1, keys: map[string]daKey{
		"filename": {max: 255, required: true}, "extension": {max: 32, form: daExtension, required: true}, "size": {number: true, required: true}}},
	"custom_agent": {says: "An agent with its own system prompt, tools, skills and memory stores.", limit: 200, files: 1, bytes: 4 * daPromptMax, unique: "name", keys: map[string]daKey{
		"name": {max: 64, form: daSlug, required: true}, "tools": {many: true, max: 256, preset: []any{}},
		"skills": {many: true, max: 128, most: daAgentSkills, of: "skill", preset: []any{}}, "memory_stores": {many: true, max: 128, of: "memory_store", preset: []any{}}}},
	"memory_store": {says: "A container of related memories.", limit: 50, files: 1, unique: "name", scoped: true, keys: map[string]daKey{
		"name": {max: 128, form: daSlug, required: true}, "description": daMustSay, "agent_types": daAgents}},
	"memory": {says: "A memory file that belongs to a memory store.", limit: 200, files: 1, bytes: daMemoryBytes, keys: map[string]daKey{
		"name": {max: 255, form: daSlugPath, required: true}, "description": daMustSay, "memory_store_id": {max: 128, of: "memory_store", required: true}}},
	"test_profile": {says: "The configuration of a release test.", files: 1, keys: map[string]daKey{
		"name": {max: 128, form: daSlug}, "description": daSays, "test_agent_type": {values: []string{"releaseUiTesting", "releaseApiTesting"}, required: true},
		"target_url": {max: 2048, form: daHTTP, required: true}, "test_personas": {many: true, values: []string{"guest", "authenticated"}},
		"api_spec": {max: daMetadataBytes}, "credentials_secret_arn": {max: 2048, form: daSecretARN}}},
	"feedback": {says: "A customer's feedback on one agent execution.", files: 1, keys: map[string]daKey{
		"agent_types": daAgents, "execution_id": {max: 128, fixed: true}}},
}

func daTooLarge(format string, args ...any) error {
	return &fault{kind: "limit", code: "ContentSizeExceededException", message: fmt.Sprintf(format, args...)}
}

// ----- metadata -----

// daMetadata reads the metadata of a request, which can be any JSON value.
func daMetadata(value any, limit int) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, invalid("metadata must be a JSON object.")
	}
	if text, err := json.Marshal(object); err != nil || len(text) > limit {
		return nil, invalid("metadata must be at most %d bytes of JSON.", limit)
	}
	return object, nil
}

func (k daKey) check(name string, value any) error {
	if k.number {
		number, _ := value.(json.Number)
		if n, err := number.Int64(); err != nil || n < 0 {
			return invalid("metadata.%s must be a whole number that is not negative.", name)
		}
		return nil
	}
	text, ok := value.(string)
	switch {
	case !ok || text == "":
		return invalid("metadata.%s must be text.", name)
	case k.values != nil:
		if !slices.Contains(k.values, text) {
			return invalid("metadata.%s must be one of %s.", name, strings.Join(k.values, ", "))
		}
	case utf8.RuneCountInString(text) > k.max:
		return invalid("metadata.%s must have at most %d characters.", name, k.max)
	case k.form != nil && !k.form.MatchString(text):
		return invalid("metadata.%s does not have the documented form.", name)
	}
	return nil
}

// check compares metadata with the documented keys of the type.
func (t daType) check(metadata map[string]any) error {
	for _, name := range slices.Sorted(maps.Keys(t.keys)) {
		key := t.keys[name]
		value, sent := metadata[name]
		if !sent {
			if key.required {
				return invalid("metadata.%s is required.", name)
			}
			continue
		}
		values := []any{value}
		if key.many {
			var ok bool
			most := daItemLimit
			if key.most > 0 {
				most = key.most
			}
			if values, ok = value.([]any); !ok || key.required && len(values) == 0 || len(values) > most {
				return invalid("metadata.%s must be a list of at most %d values, and of at least one if the key is required.", name, most)
			}
		}
		for i, item := range values {
			if err := key.check(name, item); err != nil {
				return err
			}
			if key.of != "" && slices.Contains(values[:i], item) {
				return invalid("metadata.%s names %v twice.", name, item)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(metadata)) {
		if _, known := t.keys[name]; !known {
			return invalid("metadata.%.100s is not a documented key of this asset type.", name)
		}
	}
	if t.scoped {
		agents, many := metadata["agent_types"].([]any)
		if !many {
			agents = []any{metadata["agent_type"]}
		}
		if len(agents) == 1 && agents[0] == "RELEASE_TESTING" {
			return invalid("RELEASE_TESTING cannot be the only agent type.")
		}
		if len(agents) > 1 && slices.Contains(agents, any("GENERIC")) {
			return invalid("GENERIC cannot be combined with other agent types.")
		}
	}
	return nil
}

// ----- uploaded files -----

// daFile is a file of an asset. body is nil where a request keeps the content.
type daFile struct {
	id               int64
	path             string
	body             []byte
	text             bool
	size             int
	digest           string
	metadata         map[string]any
	created, updated string
}

// daCheckPath takes only a path that stays inside of its asset.
func daCheckPath(name string) error {
	if len(name) > 512 {
		return invalid("A path must have at most 512 characters.")
	}
	if name == "" || strings.HasPrefix(name, "/") || name == "." || name == ".." || strings.HasPrefix(name, "../") || path.Clean(name) != name {
		return invalid("The path %q must name a file inside of the asset, without empty segments, . or ..", name)
	}
	return nil
}

// daBody reads the union of text and bytes.
func daBody(file *daFile, body map[string]any) error {
	if text, ok := body["text"].(string); ok {
		if len(text) > daTextBytes {
			return daTooLarge("A text must be at most %d bytes.", daTextBytes)
		}
		file.body, file.text = []byte(text), true
	} else {
		data, _ := body["bytes"].([]byte)
		file.body = append([]byte{}, data...)
	}
	file.size = len(file.body)
	return nil
}

// daContent reads the content of CreateAsset and UpdateAsset. all tells that the
// files replace every file of the asset.
func daContent(content map[string]any) (files []daFile, all bool, err error) {
	if content["sourceUrl"] != nil {
		return nil, false, invalid("content.sourceUrl is not supported: the simulator fetches nothing from a repository.")
	}
	if archive, ok := content["zip"].(map[string]any); ok {
		data, _ := archive["zipFile"].([]byte)
		files, err = daUnzip(data)
		return files, true, err
	}
	single, ok := content["file"].(map[string]any)
	if !ok {
		return nil, false, nil
	}
	file := daFile{path: dataText(single["path"])}
	if err := daCheckPath(file.path); err != nil {
		return nil, false, err
	}
	if file.metadata, err = daMetadata(single["metadata"], daFileMetadata); err != nil {
		return nil, false, err
	}
	body, _ := single["body"].(map[string]any)
	if err := daBody(&file, body); err != nil {
		return nil, false, err
	}
	return []daFile{file}, false, nil
}

var daPathForm = regexp.MustCompile(`^[a-zA-Z0-9_./ ()-]+$`)

// daUnzip reads an archive into memory. The number of entries, their names and
// the sizes that they state are checked before any of them is expanded, and no
// more than the limit is expanded whatever they state.
func daUnzip(data []byte) ([]daFile, error) {
	if len(data) > daAssetBytes {
		return nil, daTooLarge("A zip archive must be at most %d bytes.", daAssetBytes)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, invalid("content.zip.zipFile is not a zip archive.")
	}
	if len(archive.File) > daArchiveEntries {
		return nil, invalid("A zip archive must have at most %d entries.", daArchiveEntries)
	}
	seen, left, count := map[string]bool{}, uint64(daAssetBytes), 0
	for _, entry := range archive.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if err := daCheckPath(name); err != nil {
			return nil, err
		}
		folder := name != entry.Name
		switch {
		case !daPathForm.MatchString(name):
			return nil, invalid("The path %q has a character that no path of an asset has.", name)
		case seen[name]:
			return nil, invalid("The archive has the path %q twice.", name)
		case entry.Flags&1 != 0:
			return nil, invalid("The entry %q is encrypted.", name)
		case !folder && !entry.Mode().IsRegular():
			return nil, invalid("The entry %q is not a regular file.", name)
		case entry.UncompressedSize64 > left:
			return nil, daTooLarge("The files of an archive must be at most %d bytes together.", daAssetBytes)
		}
		seen[name], left = true, left-entry.UncompressedSize64
		if !folder {
			count++
		}
	}
	if count > daSkillFiles {
		return nil, invalid("A zip archive must have at most %d files.", daSkillFiles)
	}
	files, room := []daFile{}, int64(daAssetBytes)
	for _, entry := range archive.File {
		if strings.HasSuffix(entry.Name, "/") {
			continue
		}
		reader, err := entry.Open()
		if err != nil {
			return nil, invalid("The entry %q cannot be read.", entry.Name)
		}
		body, err := io.ReadAll(io.LimitReader(reader, room+1))
		reader.Close()
		if err != nil {
			return nil, invalid("The entry %q cannot be read.", entry.Name)
		}
		if room -= int64(len(body)); room < 0 {
			return nil, daTooLarge("The files of an archive must be at most %d bytes together.", daAssetBytes)
		}
		files = append(files, daFile{path: entry.Name, body: body, size: len(body), text: utf8.Valid(body) && !bytes.Contains(body, []byte{0})})
	}
	return files, nil
}

// daFrontmatter reads the name and the description of an uploaded skill from
// the block between --- lines at the start of its SKILL.md.
func daFrontmatter(files []daFile) (map[string]any, error) {
	at := slices.IndexFunc(files, func(f daFile) bool { return f.path == "SKILL.md" })
	if at < 0 || !files[at].text {
		return nil, invalid("The archive of a skill needs a SKILL.md file at its root.")
	}
	refused := invalid("SKILL.md must start with frontmatter of at most %d bytes that has a name and a description.", daFrontBytes)
	head := strings.ReplaceAll(string(files[at].body[:min(files[at].size, daFrontBytes)]), "\r\n", "\n")
	rest, opened := strings.CutPrefix(head, "---\n")
	block, _, closed := strings.Cut(rest, "\n---\n")
	if !closed {
		block, closed = strings.CutSuffix(rest, "\n---")
	}
	var front struct{ Name, Description string }
	if !opened || !closed || yaml.Unmarshal([]byte(block), &front) != nil || front.Name == "" || front.Description == "" {
		return nil, refused
	}
	return map[string]any{"name": front.Name, "description": strings.TrimSpace(front.Description)}, nil
}

// accepts checks the files that a request brings against the type.
func (t daType) accepts(files []daFile) error {
	for _, file := range files {
		switch {
		case t.files > 1 && (file.path == "scripts" || strings.HasPrefix(file.path, "scripts/")):
			return invalid("A skill with a scripts/ directory is not accepted.")
		case file.body == nil || t.bytes == 0:
		case !file.text:
			return invalid("The file of this asset type must be text.")
		case file.size > t.bytes:
			return daTooLarge("The file of this asset type must be at most %d bytes.", t.bytes)
		}
	}
	return nil
}

// ----- changes -----

// daChange is what a request does to an asset.
type daChange struct {
	metadata map[string]any
	files    []daFile
	all      bool
	drop     string
	// added and there say whether the path of a file must be new or known.
	added, there bool
}

func daAssetChange(q *request) (change daChange, err error) {
	if change.metadata, err = daMetadata(q.input["metadata"], daMetadataBytes); err != nil {
		return change, err
	}
	content, _ := q.input["content"].(map[string]any)
	change.files, change.all, err = daContent(content)
	return change, err
}

func daFileChange(q *request) (daChange, error) {
	file := daFile{path: dataText(q.input["path"])}
	if err := daCheckPath(file.path); err != nil {
		return daChange{}, err
	}
	var err error
	if file.metadata, err = daMetadata(q.input["metadata"], daFileMetadata); err != nil {
		return daChange{}, err
	}
	if body, ok := q.input["content"].(map[string]any); ok {
		err = daBody(&file, body)
	}
	return daChange{files: []daFile{file}}, err
}

func daCreateFile(q *request) (daChange, error) {
	change, err := daFileChange(q)
	change.added = true
	return change, err
}

func daUpdateFile(q *request) (daChange, error) {
	change, err := daFileChange(q)
	change.there = true
	return change, err
}

func daDeleteFile(q *request) (daChange, error) {
	return daChange{drop: dataText(q.input["path"])}, nil
}

// daAssetWrite makes the handler of an operation that changes an asset. The
// upload is read before the transaction, and after the caller is authorized.
func daAssetWrite(read func(*request) (daChange, error), answer daAssetStep) func(*request) (map[string]any, error) {
	return func(q *request) (out map[string]any, err error) {
		if err := q.agentAuthorize(daSpaceKind, "agentSpaceId"); err != nil {
			return nil, err
		}
		change, err := read(q)
		if err != nil {
			return nil, err
		}
		// The digests read all of an upload. That is done before the transaction,
		// which holds the only connection to the state.
		for i, file := range change.files {
			if file.body != nil {
				sum := sha256.Sum256(file.body)
				change.files[i].digest = hex.EncodeToString(sum[:])
			}
		}
		request := fingerprint(q.input, idempotencyMember(q.b.model.shape(q.official.Input)))
		err = q.commit(func(tx *sql.Tx) error {
			space, err := q.agentFind(tx, daSpaceKind, "", dataText(q.input["agentSpaceId"]))
			if err != nil {
				return err
			}
			id, version, err := q.daOnce(tx, request, func() (string, int64, error) { return q.daApply(tx, space, change) })
			if err != nil {
				return err
			}
			asset, err := q.agentFind(tx, daAssetKind, space.ID, id)
			if err != nil {
				return err
			}
			out, err = answer(q, tx, asset, version)
			return err
		})
		return q.agentAnswer(out, err)
	}
}

// daOnce makes a change once for a client token. The column arn keeps the ID
// and the version of the asset, from which the first answer is made again.
func (q *request) daOnce(tx *sql.Tx, request string, change func() (string, int64, error)) (id string, version int64, err error) {
	token, now := dataText(q.input[idempotencyMember(q.b.model.shape(q.official.Input))]), q.now().Unix()
	if token == "" {
		return change()
	}
	var previous, outcome string
	err = tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		daModel, q.region, q.op.Name, token, now-tokenLifetime(daModel, q.op.Name)).Scan(&previous, &outcome)
	if err == nil {
		if previous != request {
			return "", 0, &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
		}
		id, text, _ := strings.Cut(outcome, " ")
		if version, err = strconv.ParseInt(text, 10, 64); err != nil {
			return "", 0, err
		}
		var kept int
		err = tx.QueryRow("SELECT count(*) FROM aws_devops_agent_versions v JOIN aws_catalog_resources r ON r.arn=v.asset WHERE r.service=? AND r.region=? AND r.kind=? AND r.id=? AND v.version=?",
			daModel, q.region, daAssetKind, id, version).Scan(&kept)
		if err == nil && kept == 0 {
			err = &fault{kind: "conflict", message: "The asset version created with this client token no longer exists."}
		}
		return id, version, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	if id, version, err = change(); err != nil {
		return "", 0, err
	}
	if err := q.purgeTokens(tx, daModel); err != nil {
		return "", 0, err
	}
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&held); err != nil {
		return "", 0, err
	}
	if held >= maxIdempotencyRows {
		return "", 0, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	return id, version, exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", daModel, q.region, q.op.Name, token, request, fmt.Sprintf("%s %d", id, version), now))
}

// daApply writes the next version of an asset, or the first one of a new asset.
func (q *request) daApply(tx *sql.Tx, space row, change daChange) (string, int64, error) {
	now := q.now().Format(time.RFC3339Nano)
	id, fresh := dataText(q.input["assetId"]), q.op.Name == "CreateAsset"
	asset := row{Service: daModel, Region: q.region, Kind: daAssetKind, Parent: space.ID, Tags: map[string]string{}}
	metadata := map[string]any{}
	if fresh {
		id = newID("uuid", "")
		asset.ID, asset.Name, asset.ARN = id, id, q.formatARN(q.b.spec.resource(daAssetKind), id, "", &space)
		asset.Document = map[string]any{"assetId": id, "assetType": q.input["assetType"], "createdAt": now, "version": 0}
	} else {
		var err error
		if asset, err = q.agentFind(tx, daAssetKind, space.ID, id); err != nil {
			return "", 0, err
		}
		held, _ := asset.Document["metadata"].(map[string]any)
		maps.Copy(metadata, held)
	}
	name := dataText(asset.Document["assetType"])
	kind, known := daTypes[name]
	if !known {
		return "", 0, invalid("assetType must be one of %s.", strings.Join(slices.Sorted(maps.Keys(daTypes)), ", "))
	}
	for key, spec := range kind.keys {
		if spec.preset != nil && fresh {
			metadata[key] = spec.preset
		}
		if _, sent := change.metadata[key]; sent && spec.fixed && !fresh {
			return "", 0, invalid("metadata.%s cannot be changed.", key)
		}
	}
	maps.Copy(metadata, change.metadata)
	if _, skill := kind.keys["status"]; !skill {
		// "the field is dropped from the response"
		delete(metadata, "status")
	}
	if change.all {
		if kind.files == 1 {
			return "", 0, invalid("Only a skill can be a zip archive.")
		}
		front, err := daFrontmatter(change.files)
		if err != nil {
			return "", 0, err
		}
		maps.Copy(metadata, front)
	}
	if err := kind.check(metadata); err != nil {
		return "", 0, err
	}
	if err := kind.accepts(change.files); err != nil {
		return "", 0, err
	}
	if err := daCheckPrompt(name, change.files); err != nil {
		return "", 0, err
	}
	for _, key := range slices.Sorted(maps.Keys(kind.keys)) {
		if of := kind.keys[key].of; of != "" {
			ids, many := metadata[key].([]any)
			if !many {
				ids = []any{metadata[key]}
			}
			for _, item := range ids {
				if err := daNamed(tx, q.region, space.ID, of, dataText(item)); err != nil {
					return "", 0, err
				}
			}
		}
	}
	number, _ := Number(asset.Document["version"])
	version := int64(number) + 1
	asset.Document["metadata"], asset.Document["version"], asset.Document["updatedAt"] = metadata, version, now
	if fresh {
		held, err := countKind(tx, daModel, q.region, daAssetKind, space.ID)
		if err != nil {
			return "", 0, err
		}
		if held >= daAssetLimit {
			return "", 0, &fault{kind: "limit", message: fmt.Sprintf("The simulator holds at most %d assets in an agent space.", daAssetLimit)}
		}
		if asset.Seq, err = nextSeq(tx); err != nil {
			return "", 0, err
		}
		if err := insertUnchecked(tx, asset); err != nil {
			return "", 0, err
		}
	} else if err := updateUnchecked(tx, asset); err != nil {
		return "", 0, err
	}
	text, err := json.Marshal(metadata)
	if err != nil {
		return "", 0, err
	}
	if err := exactlyOne(tx.Exec("INSERT INTO aws_devops_agent_versions VALUES(?,?,?,?)", asset.ARN, version, string(text), now)); err != nil {
		return "", 0, err
	}
	if err := daWriteFiles(tx, asset.ARN, version, now, kind, change); err != nil {
		return "", 0, err
	}
	if err := q.daWithinLimits(tx, space, name, kind, metadata); err != nil {
		return "", 0, err
	}
	return id, version, withinBudget(tx)
}

func daCheckPrompt(kind string, files []daFile) error {
	for _, file := range files {
		if n := utf8.RuneCount(file.body); kind == "custom_agent" && file.body != nil && (n < daPromptMin || n > daPromptMax) {
			return invalid("The system prompt of a custom agent must have %d to %d characters.", daPromptMin, daPromptMax)
		}
	}
	return nil
}

// daNamed checks that an ID names an asset of a type in a space.
func daNamed(db querier, region, space, kind, id string) error {
	refusal := invalid("%q is not the assetId of a %s in this agent space.", id, kind)
	r, err := findBy(db, daModel, region, daAssetKind, space, id, "id")
	if err != nil {
		return missingAs(err, refusal)
	}
	if r.Document["assetType"] != kind {
		return refusal
	}
	return nil
}

// daWriteFiles ends the files that the change replaces at the version before
// and adds the new ones.
func daWriteFiles(tx *sql.Tx, asset string, version int64, now string, kind daType, change daChange) error {
	held, err := daFiles(tx, asset, version-1)
	if err != nil {
		return err
	}
	current, ended := map[string]daFile{}, []int64{}
	for _, file := range held {
		if change.all || file.path == change.drop {
			ended = append(ended, file.id)
			continue
		}
		current[file.path] = file
	}
	if change.drop != "" && len(ended) == 0 {
		return agentMissing("file", change.drop)
	}
	for _, file := range change.files {
		old, exists := current[file.path]
		switch {
		case exists && change.added:
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("The file %s already exists.", file.path)}
		case !exists && change.there:
			return agentMissing("file", file.path)
		}
		file.created, file.updated = now, now
		if exists {
			ended = append(ended, old.id)
			file.created = old.created
			merged := maps.Clone(old.metadata)
			maps.Copy(merged, file.metadata)
			file.metadata = merged
			if file.body == nil {
				file.text, file.size, file.digest = old.text, old.size, old.digest
			}
		}
		metadata, err := json.Marshal(file.metadata)
		if err != nil {
			return err
		}
		if len(metadata) > daFileMetadata {
			return invalid("metadata must be at most %d bytes of JSON.", daFileMetadata)
		}
		if file.body != nil {
			if _, err := tx.Exec("INSERT INTO aws_devops_agent_bodies VALUES(?,?,?,?) ON CONFLICT DO NOTHING", asset, file.digest, file.size, file.body); err != nil {
				return err
			}
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_devops_agent_files(asset, path, first, text, size, digest, metadata, created, updated) VALUES(?,?,?,?,?,?,?,?,?)",
			asset, file.path, version, file.text, file.size, file.digest, string(metadata), file.created, now)); err != nil {
			return err
		}
		current[file.path] = file
	}
	for _, id := range ended {
		if err := exactlyOne(tx.Exec("UPDATE aws_devops_agent_files SET last=? WHERE id=?", version-1, id)); err != nil {
			return err
		}
	}
	total := 0
	for _, file := range current {
		total += file.size
	}
	switch {
	case len(current) == 0:
		return invalid("An asset must keep at least one file.")
	case len(current) > kind.files:
		return invalid("An asset of this type has at most %d file(s).", kind.files)
	case total > daAssetBytes:
		return daTooLarge("The files of an asset must be at most %d bytes together.", daAssetBytes)
	}
	for _, old := range []string{"DELETE FROM aws_devops_agent_versions WHERE asset=? AND version<=?", "DELETE FROM aws_devops_agent_files WHERE asset=? AND last<=?"} {
		if _, err := tx.Exec(old, asset, version-daVersionLimit); err != nil {
			return err
		}
	}
	_, err = tx.Exec("DELETE FROM aws_devops_agent_bodies WHERE asset=? AND digest NOT IN (SELECT digest FROM aws_devops_agent_files WHERE asset=?)", asset, asset)
	return err
}

// daWithinLimits checks what the space holds after a change.
func (q *request) daWithinLimits(tx *sql.Tx, space row, name string, kind daType, metadata map[string]any) error {
	alike := func(key string, value any) (n int, err error) {
		err = tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND json_extract(document,'$.assetType')=? AND json_extract(document,?)=?",
			daModel, q.region, daAssetKind, space.ID, name, "$."+key, value).Scan(&n)
		return n, err
	}
	if kind.unique != "" {
		if n, err := alike("metadata."+kind.unique, metadata[kind.unique]); err != nil {
			return err
		} else if n > 1 {
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("The agent space already has an asset of type %s with the %s %s.", name, kind.unique, metadata[kind.unique])}
		}
	}
	if kind.limit > 0 {
		key, value := "assetType", any(name)
		if name == "memory" {
			key, value = "metadata.memory_store_id", metadata["memory_store_id"]
		}
		if n, err := alike(key, value); err != nil {
			return err
		} else if n > kind.limit {
			return &fault{kind: "limit", message: fmt.Sprintf("There can be at most %d assets of type %s.", kind.limit, name)}
		}
	}
	var held int64
	if err := tx.QueryRow(`SELECT (SELECT coalesce(sum(size+200),0) FROM aws_devops_agent_bodies)
		+(SELECT coalesce(sum(length(CAST(metadata AS BLOB))+length(path)+300),0) FROM aws_devops_agent_files)
		+(SELECT coalesce(sum(length(CAST(metadata AS BLOB))+200),0) FROM aws_devops_agent_versions)`).Scan(&held); err != nil {
		return err
	}
	if held > daStoredBytes {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator keeps at most %d bytes of asset files and versions.", daStoredBytes)}
	}
	return nil
}

// daAssetUnused refuses the deletion of an asset that is still named.
func daAssetUnused(tx querier, r row) error {
	var users int
	err := tx.QueryRow(`SELECT count(*) FROM aws_catalog_resources a WHERE service=? AND region=? AND parent=? AND (
		kind=? AND (EXISTS(SELECT 1 FROM json_each(a.document,'$.metadata.skills') WHERE value=?) OR EXISTS(SELECT 1 FROM json_each(a.document,'$.metadata.memory_stores') WHERE value=?))
		OR kind=? AND json_extract(document,'$.action.task.agent')=?)`,
		daModel, r.Region, r.Parent, daAssetKind, r.ID, r.ID, daTriggerKind, "custom:"+r.ID).Scan(&users)
	if err == nil && users > 0 {
		return &fault{kind: "dependents", code: "ConflictException", message: fmt.Sprintf("%d custom agents or triggers name the asset %s.", users, r.ID)}
	}
	return err
}

// daDeleteMemories deletes the memories of a store with it, as the console does.
func daDeleteMemories(_ *request, tx *sql.Tx, r *row) error {
	_, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND json_extract(document,'$.metadata.memory_store_id')=?",
		daModel, r.Region, daAssetKind, r.Parent, r.ID)
	return err
}

// ----- reads -----

// daAssetStep answers for one version of an asset.
type daAssetStep func(q *request, tx *sql.Tx, asset row, version int64) (map[string]any, error)

func daAssetRead(step daAssetStep) func(*request) (map[string]any, error) {
	return daReads(func(q *request, tx *sql.Tx, space row) (map[string]any, error) {
		asset, err := q.agentFind(tx, daAssetKind, space.ID, dataText(q.input["assetId"]))
		if err != nil {
			return nil, err
		}
		version, asked := q.input["assetVersion"].(int64)
		if !asked {
			newest, _ := Number(asset.Document["version"])
			version = int64(newest)
		}
		return step(q, tx, asset, version)
	})
}

type daVersion struct {
	number            int64
	metadata, created string
}

// daVersions reads the kept versions of an asset, or one of them.
func daVersions(tx *sql.Tx, asset string, only int64) ([]daVersion, error) {
	rows, err := tx.Query("SELECT version, metadata, created FROM aws_devops_agent_versions WHERE asset=? AND (?=0 OR version=?) ORDER BY version", asset, only, only)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := []daVersion{}
	for rows.Next() {
		var v daVersion
		if err := rows.Scan(&v.number, &v.metadata, &v.created); err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if only != 0 && len(versions) == 0 {
		return nil, agentMissing("asset version", strconv.FormatInt(only, 10))
	}
	return versions, nil
}

func daObject(text string) (object map[string]any, err error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	err = decoder.Decode(&object)
	return object, err
}

// daFiles lists the files of a version without their content.
func daFiles(tx *sql.Tx, asset string, version int64) ([]daFile, error) {
	rows, err := tx.Query("SELECT id, path, text, size, digest, metadata, created, updated FROM aws_devops_agent_files WHERE asset=? AND first<=? AND (last IS NULL OR last>=?) ORDER BY id", asset, version, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := []daFile{}
	for rows.Next() {
		var file daFile
		var metadata string
		if err := rows.Scan(&file.id, &file.path, &file.text, &file.size, &file.digest, &metadata, &file.created, &file.updated); err != nil {
			return nil, err
		}
		if file.metadata, err = daObject(metadata); err != nil {
			return nil, err
		}
		if file.metadata == nil {
			file.metadata = map[string]any{}
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

func (f daFile) view(version int64) map[string]any {
	out := map[string]any{"path": f.path, "version": version, "createdAt": f.created, "updatedAt": f.updated}
	if len(f.metadata) > 0 {
		out["metadata"] = f.metadata
	}
	return out
}

func daGetAsset(_ *request, tx *sql.Tx, asset row, version int64) (map[string]any, error) {
	versions, err := daVersions(tx, asset.ARN, version)
	if err != nil {
		return nil, err
	}
	metadata, err := daObject(versions[0].metadata)
	if err != nil {
		return nil, err
	}
	return map[string]any{"asset": map[string]any{"assetId": asset.ID, "assetType": asset.Document["assetType"], "metadata": metadata,
		"version": version, "createdAt": asset.Document["createdAt"], "updatedAt": versions[0].created}}, nil
}

func daListVersions(q *request, tx *sql.Tx, asset row, _ int64) (map[string]any, error) {
	versions, err := daVersions(tx, asset.ARN, 0)
	if err != nil {
		return nil, err
	}
	return agentPage(q, "items", versions, func(v daVersion) int64 { return v.number }, false, func(v daVersion) any {
		return map[string]any{"version": v.number, "createdAt": v.created, "updatedAt": v.created}
	})
}

func daListFiles(q *request, tx *sql.Tx, asset row, version int64) (map[string]any, error) {
	if _, err := daVersions(tx, asset.ARN, version); err != nil {
		return nil, err
	}
	files, err := daFiles(tx, asset.ARN, version)
	if err != nil {
		return nil, err
	}
	return agentPage(q, "items", files, func(f daFile) int64 { return f.id }, false, func(f daFile) any { return f.view(version) })
}

func daGetFile(q *request, tx *sql.Tx, asset row, version int64) (map[string]any, error) {
	if _, err := daVersions(tx, asset.ARN, version); err != nil {
		return nil, err
	}
	files, err := daFiles(tx, asset.ARN, version)
	if err != nil {
		return nil, err
	}
	name := dataText(q.input["path"])
	at := slices.IndexFunc(files, func(f daFile) bool { return f.path == name })
	if at < 0 {
		return nil, agentMissing("file", name)
	}
	body, err := files[at].content(tx, asset)
	if err != nil {
		return nil, err
	}
	out := files[at].view(version)
	if files[at].text {
		out["content"] = map[string]any{"text": string(body)}
	} else {
		out["content"] = map[string]any{"bytes": base64.StdEncoding.EncodeToString(body)}
	}
	return map[string]any{"file": out}, nil
}

func (f daFile) content(tx *sql.Tx, asset row) (body []byte, err error) {
	err = tx.QueryRow("SELECT body FROM aws_devops_agent_bodies WHERE asset=? AND digest=?", asset.ARN, f.digest).Scan(&body)
	return body, err
}

// daGetContent packs the files of a version into an archive, after the read of
// them has ended. The same version always gives the same bytes.
func daGetContent(q *request) (map[string]any, error) {
	var files []daFile
	var version daVersion
	if _, err := daAssetRead(func(_ *request, tx *sql.Tx, asset row, number int64) (map[string]any, error) {
		versions, err := daVersions(tx, asset.ARN, number)
		if err != nil {
			return nil, err
		}
		version = versions[0]
		if files, err = daFiles(tx, asset.ARN, number); err != nil {
			return nil, err
		}
		for i := range files {
			if files[i].body, err = files[i].content(tx, asset); err != nil {
				return nil, err
			}
		}
		return map[string]any{}, nil
	})(q); err != nil {
		return nil, err
	}
	made, err := time.Parse(time.RFC3339Nano, version.created)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	for _, file := range files {
		entry, err := archive.CreateHeader(&zip.FileHeader{Name: file.path, Method: zip.Deflate, Modified: made})
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(file.body); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return q.agentAnswer(map[string]any{"content": map[string]any{"zipFile": base64.StdEncoding.EncodeToString(out.Bytes())}, "version": version.number}, nil)
}

func daDone(*request, *sql.Tx, row, int64) (map[string]any, error) { return map[string]any{}, nil }

func daUpdatedBetween(input, document map[string]any) bool {
	return daBetween(document["updatedAt"], input["updatedAfter"], input["updatedBefore"])
}

func (q *request) daListAssetTypes() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(daTypes))
	return q.agentAnswer(agentPage(q, "items", names, func(name string) int64 { return int64(slices.Index(names, name)) + 1 }, false, func(name string) any {
		return map[string]any{"assetType": name, "description": daTypes[name].says}
	}))
}
