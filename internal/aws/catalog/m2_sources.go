package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/mainframe"
)

// The batch sources of an application version: the JCL and COBOL members that
// its definition names in Amazon S3. They are read once, when the version is
// created, with the permissions of the caller, as the API permissions reference
// of the user guide lists for CreateApplication and UpdateApplication. Later
// changes in the bucket therefore need a new version.

// Limits of the batch sources, data sets and jobs. All are simulator choices.
const (
	m2MaxMembers       = 200
	m2MaxSourceBytes   = 512 << 10 // of one version
	m2MaxStoredSources = 16 << 20  // of the account
	m2MaxDataSets      = 100       // of one application
	m2MaxStoredData    = 32 << 20  // of the account
	m2MaxJobs          = 200       // executions that one application remembers
	m2MaxWaitingJobs   = 10        // unfinished executions of one application
	m2MaxTasks         = 100       // import and export tasks that one application remembers
	m2MaxTaskDataSets  = 20
	m2MaxDeployments   = 100              // that one application remembers
	m2MaxParameters    = 50               // of one job
	m2MaxHistory       = 8 << 20          // bytes of all deployments, tasks and executions of the account
	m2ReadTime         = 10 * time.Second // to compile the programs of a new version
)

const m2BatchSchema = `CREATE TABLE IF NOT EXISTS aws_m2_sources(
	application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	version INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('jcl','program','copy')), name TEXT NOT NULL, source TEXT NOT NULL,
	PRIMARY KEY(application_arn, version, kind, name));
CREATE TABLE IF NOT EXISTS aws_m2_data_sets(
	application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, name TEXT NOT NULL,
	length INTEGER NOT NULL CHECK(length >= 1), data BLOB NOT NULL,
	created TEXT NOT NULL, updated TEXT NOT NULL, referenced TEXT NOT NULL,
	PRIMARY KEY(application_arn, name));
CREATE TABLE IF NOT EXISTS aws_m2_history(
	seq INTEGER PRIMARY KEY AUTOINCREMENT, application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	kind TEXT NOT NULL CHECK(kind IN ('deployment','import','export','job')), id TEXT NOT NULL UNIQUE,
	token TEXT NOT NULL, fingerprint TEXT NOT NULL, created INTEGER NOT NULL,
	name TEXT NOT NULL, status TEXT NOT NULL, work TEXT NOT NULL, document TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_m2_history_entries ON aws_m2_history(application_arn, kind, seq)`

// MainframeObjects is the local S3 store for applications of AWS Mainframe
// Modernization. The caller has authorized the access; a refusal of the store
// is an *ObjectRefusal.
type MainframeObjects struct {
	// List returns the objects directly below a prefix that ends in "/", or the
	// one object with that key, of a bucket in the Region.
	List func(ctx context.Context, tx *sql.Tx, region, bucket, key string, maxObjects, maxBytes int) ([]ComprehendS3Object, error)
	// Write stores one object in a bucket of the Region.
	Write func(ctx context.Context, tx *sql.Tx, region, bucket, key, contentType string, data []byte) error
}

// m2Batch is the part of a Rocket Software (microfocus) application definition
// that batch jobs use.
type m2Batch struct {
	template string // template-version
	jcl      m2Location
	programs []m2Location
	aliases  map[string]string
	classes  string // job classes that an initiator runs
}

type m2Location struct{ bucket, prefix string }

type m2Member struct{ kind, name, source string }

// m2ReadDefinition returns the batch settings of a definition, or nil when it
// has none: such an application can be stored and not deployed.
func m2ReadDefinition(engine any, content string) (*m2Batch, error) {
	var d struct {
		Template any `json:"template-version"`
		Sources  []struct {
			ID         string            `json:"source-id"`
			Type       string            `json:"source-type"`
			Properties map[string]string `json:"properties"`
		} `json:"source-locations"`
		Definition struct {
			Batch *struct {
				Initiators []struct {
					Classes []string `json:"classes"`
				} `json:"initiators"`
				JCL     string `json:"jcl-file-location"`
				Path    string `json:"program-path"`
				Aliases []struct {
					Alias   string `json:"alias"`
					Program string `json:"program"`
				} `json:"aliases"`
			} `json:"batch-settings"`
		} `json:"definition"`
	}
	if engine != "microfocus" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(content), &d); err != nil {
		return nil, invalid("The application definition does not have the documented structure: %v.", err)
	}
	settings := d.Definition.Batch
	if settings == nil {
		return nil, nil
	}
	locate := func(member, text string) (m2Location, error) {
		id, rest, closed := strings.Cut(strings.TrimPrefix(text, "${"), "}")
		for _, source := range d.Sources {
			if !closed || !strings.HasPrefix(text, "${") || source.ID != id {
				continue
			}
			bucket := strings.TrimPrefix(source.Properties["s3-bucket"], "arn:aws:s3:::")
			prefix := strings.TrimPrefix(path.Join("/", source.Properties["s3-key-prefix"], rest), "/")
			if source.Type != "s3" || bucket == "" || prefix == "" {
				return m2Location{}, invalid("The source location %s needs source-type s3, s3-bucket and s3-key-prefix.", id)
			}
			return m2Location{bucket, prefix + "/"}, nil
		}
		return m2Location{}, invalid("%s must be ${source-id}/folder with the source-id of a source location, not %q.", member, text)
	}
	batch := &m2Batch{template: dataText(d.Template), aliases: map[string]string{}}
	var err error
	if batch.jcl, err = locate("jcl-file-location", settings.JCL); err != nil {
		return nil, err
	}
	for _, folder := range strings.Split(settings.Path, ":") {
		if !strings.HasPrefix(folder, "${") {
			continue // A folder of Amazon EFS, which no environment here mounts.
		}
		at, err := locate("program-path", folder)
		if err != nil {
			return nil, err
		}
		batch.programs = append(batch.programs, at)
	}
	for _, initiator := range settings.Initiators {
		batch.classes += strings.Join(initiator.Classes, "")
	}
	if batch.classes == "" {
		return nil, invalid("batch-settings needs an initiator with at least one job class.")
	}
	for _, alias := range settings.Aliases {
		batch.aliases[strings.ToUpper(alias.Alias)] = strings.ToUpper(alias.Program)
	}
	return batch, nil
}

// m2Load reads and compiles the batch sources of the definition in the request.
// It runs before the change of the application begins.
func (q *request) m2Load(engine any) error {
	definition, _ := q.input["definition"].(map[string]any)
	content, given := definition["content"].(string)
	if !given {
		return nil
	}
	batch, err := m2ReadDefinition(engine, content)
	if err != nil || batch == nil {
		return err
	}
	if batch.template != "2.0" {
		return invalid("The template-version of a definition with batch-settings must be 2.0, the only documented value.")
	}
	var members []m2Member
	left := m2MaxSourceBytes
	for i, at := range append([]m2Location{batch.jcl}, batch.programs...) {
		objects, err := q.m2Objects(at.bucket, at.prefix, m2MaxMembers-len(members), left)
		if refused := (*ObjectRefusal)(nil); errors.As(err, &refused) {
			return invalid("%s", refused.Message)
		}
		if err != nil {
			return err
		}
		for _, object := range objects {
			member, err := m2NewMember(object, i == 0)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(members, func(m m2Member) bool { return m.kind == member.kind && m.name == member.name }) {
				return invalid("The batch sources have two %s members named %s.", member.kind, member.name)
			}
			members = append(members, member)
			left -= len(object.Data)
		}
	}
	m2Translating.Lock()
	defer m2Translating.Unlock()
	ctx, stop := context.WithTimeout(q.ctx, m2ReadTime)
	defer stop()
	if err := m2Library(members).Check(ctx); err != nil {
		return invalid("The COBOL program is refused: %v", err)
	}
	q.m2Members = members
	return nil
}

// m2Objects reads the objects directly below a prefix that ends in "/", or one
// object, with the permissions of the caller. It asks for them outside its
// transaction, because the policies are in the same store.
func (q *request) m2Objects(bucket, key string, maxObjects, maxBytes int) ([]ComprehendS3Object, error) {
	const arn = "arn:aws:s3:::"
	folder := strings.HasSuffix(key, "/")
	action, resource := "s3:GetObject", arn+bucket+"/"+key
	if folder {
		action, resource = "s3:ListBucket", arn+bucket
	}
	if err := q.authorizeAction(action, resource); err != nil {
		return nil, err
	}
	if q.e.cfg.MainframeS3.List == nil {
		return nil, &ObjectRefusal{Message: "The local S3 store is not connected."}
	}
	var objects []ComprehendS3Object
	err := q.m2Read(func(tx *sql.Tx) (err error) {
		objects, err = q.e.cfg.MainframeS3.List(q.ctx, tx, q.region, bucket, key, maxObjects, maxBytes)
		return err
	})
	if err != nil || !folder {
		return objects, err
	}
	for _, object := range objects {
		if err := q.authorizeAction("s3:GetObject", arn+bucket+"/"+object.Key); err != nil {
			return nil, err
		}
	}
	return objects, nil
}

func m2NewMember(object ComprehendS3Object, jcl bool) (m2Member, error) {
	file := path.Base(object.Key)
	if !utf8.Valid(object.Data) || strings.ContainsRune(string(object.Data), 0) {
		return m2Member{}, invalid("%s is not text. The simulator interprets sources and cannot run a compiled program.", object.Key)
	}
	extension := strings.ToLower(path.Ext(file))
	name := strings.ToUpper(strings.TrimSuffix(file, path.Ext(file)))
	switch {
	case jcl:
		return m2Member{"jcl", file, string(object.Data)}, nil
	case extension == ".cbl" || extension == ".cob":
		return m2Member{"program", name, string(object.Data)}, nil
	case extension == ".cpy":
		return m2Member{"copy", name, string(object.Data)}, nil
	}
	return m2Member{}, invalid("%s is neither a COBOL source (.cbl, .cob) nor a COPY member (.cpy).", object.Key)
}

// m2Translating lets one request at a time translate programs or JCL, because
// each may take the memory of a job.
var m2Translating sync.Mutex

// m2Library is what the JCL of a version can run.
func m2Library(members []m2Member) *mainframe.Library {
	sources := map[string]map[string]string{"program": {}, "copy": {}, "jcl": {}}
	for _, member := range members {
		sources[member.kind][member.name] = member.source
	}
	return mainframe.NewLibrary(sources["program"], sources["copy"])
}

// m2StoreMembers keeps the sources of a new version: those of its definition
// or, for a version with another description only, those of the version before.
func (q *request) m2StoreMembers(tx *sql.Tx, arn string, version int64, engine any) error {
	if definition, defined := q.input["definition"].(map[string]any); defined {
		// m2PassRole reads no sources for a client token that it knows. The token
		// can lose its row before this transaction, which then creates a version.
		if batch, err := m2ReadDefinition(engine, dataText(definition["content"])); err != nil {
			return err
		} else if batch != nil && len(q.m2Members) == 0 {
			return q.m2Conflict("The client token expired during the request. Send it again.")
		}
	} else {
		_, err := tx.ExecContext(q.ctx, `INSERT INTO aws_m2_sources SELECT application_arn, ?, kind, name, source FROM aws_m2_sources WHERE application_arn=? AND version=?`, version, arn, version-1)
		if err != nil {
			return err
		}
	}
	for _, member := range q.m2Members {
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_m2_sources VALUES(?,?,?,?,?)", arn, version, member.kind, member.name, member.source)); err != nil {
			return err
		}
	}
	var stored int64
	if err := tx.QueryRowContext(q.ctx, "SELECT coalesce(sum(length(CAST(source AS BLOB))),0) FROM aws_m2_sources").Scan(&stored); err != nil {
		return err
	}
	if stored > m2MaxStoredSources {
		return invalid("The simulator keeps at most %d bytes of batch sources for all application versions of the account.", m2MaxStoredSources)
	}
	return nil
}

// m2ReadMembers reads the sources of a stored version.
func m2ReadMembers(ctx context.Context, tx *sql.Tx, arn string, version int64) ([]m2Member, error) {
	rows, err := tx.QueryContext(ctx, "SELECT kind, name, source FROM aws_m2_sources WHERE application_arn=? AND version=? ORDER BY kind, name", arn, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []m2Member
	for rows.Next() {
		var m m2Member
		if err := rows.Scan(&m.kind, &m.name, &m.source); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// m2VersionBatch returns the batch settings of a stored version, or why the
// simulator cannot deploy it.
func (q *request) m2VersionBatch(tx *sql.Tx, app row, version int64) (*m2Batch, error) {
	var content string
	var sources int
	err := tx.QueryRowContext(q.ctx, `SELECT content, (SELECT count(*) FROM aws_m2_sources s WHERE s.application_arn=v.application_arn AND s.version=v.version)
 FROM aws_m2_application_versions v WHERE application_arn=? AND version=?`, app.ARN, version).Scan(&content, &sources)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: fmt.Sprintf("Version %d of application %s does not exist.", version, app.ID)}
	}
	if err != nil {
		return nil, err
	}
	if app.Document["engineType"] != "microfocus" {
		return nil, invalid("The simulator has no AWS Transform for mainframe (bluage) runtime. It runs the batch jobs of microfocus applications.")
	}
	batch, err := m2ReadDefinition("microfocus", content)
	if err != nil {
		return nil, err
	}
	if batch == nil {
		return nil, invalid("Version %d has no batch-settings in its definition. The simulator runs batch jobs only.", version)
	}
	if sources == 0 {
		return nil, invalid("Version %d was stored without its batch sources. Update the application with its definition.", version)
	}
	return batch, nil
}
