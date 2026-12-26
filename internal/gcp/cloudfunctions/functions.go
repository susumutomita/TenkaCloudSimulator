package cloudfunctions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/eventarc"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// code has the files of the function and guest.py. kind and entry are what
// the check of the deployment found: http or cloudevent, and the name in main.py.
const schema = `CREATE TABLE IF NOT EXISTS gcp_cloudfunctions_functions(
 project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL, code BLOB NOT NULL,
 kind TEXT NOT NULL, entry TEXT NOT NULL, revision INTEGER NOT NULL,
 PRIMARY KEY(project, location, id))`

const (
	maxFunctions   = 50
	maxDescription = 1000 // characters
	maxEnvironment = 50
	maxVariables   = 7 << 10 // bytes of names and values
	maxSeconds     = 20
	memory         = "128Mi"
	runtimeName    = "python312"
)

type (
	environment string
	state       string
	ingress     string
	retry       string
)

func (e *environment) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "environment", "ENVIRONMENT_UNSPECIFIED", "GEN_1", "GEN_2")
	*e = environment(name)
	return err
}

func (s *state) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "state", "STATE_UNSPECIFIED", "ACTIVE", "FAILED", "DEPLOYING", "DELETING", "UNKNOWN", "DETACHING", "DETACH_FAILED")
	*s = state(name)
	return err
}

func (i *ingress) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "ingressSettings", "INGRESS_SETTINGS_UNSPECIFIED", "ALLOW_ALL", "ALLOW_INTERNAL_ONLY", "ALLOW_INTERNAL_AND_GCLB")
	*i = ingress(name)
	return err
}

func (r *retry) UnmarshalJSON(raw []byte) error {
	name, err := regional.Enum(raw, "retryPolicy", "RETRY_POLICY_UNSPECIFIED", "RETRY_POLICY_DO_NOT_RETRY", "RETRY_POLICY_RETRY")
	*r = retry(name)
	return err
}

// function is a google.cloud.functions.v2.Function.
type function struct {
	Name          string        `json:"name,omitempty"`
	Description   string        `json:"description,omitempty"`
	BuildConfig   buildConfig   `json:"buildConfig,omitzero"`
	ServiceConfig serviceConfig `json:"serviceConfig,omitzero"`
	EventTrigger  eventTrigger  `json:"eventTrigger,omitzero"`
	State         state         `json:"state,omitempty"`
	Environment   environment   `json:"environment,omitempty"`
	Labels        rest.Labels   `json:"labels,omitempty"`
	CreateTime    string        `json:"createTime,omitempty"`
	UpdateTime    string        `json:"updateTime,omitempty"`
	URL           string        `json:"url,omitempty"`
}

type buildConfig struct {
	Runtime          string     `json:"runtime,omitempty"`
	EntryPoint       string     `json:"entryPoint,omitempty"`
	Source           source     `json:"source,omitzero"`
	SourceProvenance provenance `json:"sourceProvenance,omitzero"`
}

type source struct {
	StorageSource storageSource `json:"storageSource,omitzero"`
}

type provenance struct {
	ResolvedStorageSource storageSource `json:"resolvedStorageSource,omitzero"`
}

type storageSource struct {
	Bucket     string `json:"bucket,omitempty"`
	Object     string `json:"object,omitempty"`
	Generation string `json:"generation,omitempty"`
}

type serviceConfig struct {
	TimeoutSeconds       int        `json:"timeoutSeconds,omitempty"`
	AvailableMemory      string     `json:"availableMemory,omitempty"`
	EnvironmentVariables rest.Texts `json:"environmentVariables,omitempty"`
	MaxInstanceCount     int        `json:"maxInstanceCount,omitempty"`
	Concurrency          int        `json:"maxInstanceRequestConcurrency,omitempty"`
	IngressSettings      ingress    `json:"ingressSettings,omitempty"`
	AllTraffic           *bool      `json:"allTrafficOnLatestRevision,omitempty"`
	Revision             string     `json:"revision,omitempty"`
	URI                  string     `json:"uri,omitempty"`
}

type eventTrigger struct {
	Trigger       string            `json:"trigger,omitempty"`
	TriggerRegion string            `json:"triggerRegion,omitempty"`
	EventType     string            `json:"eventType,omitempty"`
	EventFilters  []eventarc.Filter `json:"eventFilters,omitempty"`
	RetryPolicy   retry             `json:"retryPolicy,omitempty"`
}

// record is a stored function.
type record struct {
	function
	location, id string
	code         []byte
	kind, entry  string
	revision     int
}

const unknownMember = "The simulator runs the function in its own interpreter. It has no build, service account, secret, network or tuning settings for it."

// fields are what a patch can change.
var fields = []string{"description", "labels", "buildConfig", "serviceConfig", "eventTrigger"}

var (
	functionID = regexp.MustCompile(`^[a-z][a-z0-9-]{2,61}[a-z0-9]$`)
	entryPoint = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	variable   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func validID(collection, id string) bool {
	switch collection {
	case "functions":
		return len(id) <= 63 && functionID.MatchString(id)
	case "operations":
		return regional.ValidOperation(id)
	}
	return false
}

// settle refuses what the simulator cannot do and fills in the defaults.
func (f *function) settle() error {
	if len(f.Description) > 4*maxDescription || utf8.RuneCountInString(f.Description) > maxDescription {
		return rest.Invalid("The description has more than %d characters.", maxDescription)
	}
	if f.Environment == "GEN_1" {
		return rest.Invalid("The simulator has no 1st gen functions, so environment can only be GEN_2.")
	}
	b, s := &f.BuildConfig, &f.ServiceConfig
	switch {
	case b.Runtime == "":
		return rest.Invalid("buildConfig.runtime is required. The simulator has %s.", runtimeName)
	case b.Runtime != runtimeName:
		return rest.Invalid("The simulator has no runtime %.64q, only %s.", b.Runtime, runtimeName)
	case b.EntryPoint != "" && (len(b.EntryPoint) > 128 || !entryPoint.MatchString(b.EntryPoint)):
		return rest.Invalid("buildConfig.entryPoint must be the name of a Python function.")
	case s.TimeoutSeconds < 0 || s.TimeoutSeconds > maxSeconds:
		return rest.Invalid("The simulator runs a function for at most %d seconds, so serviceConfig.timeoutSeconds can be from 1 to %d.", maxSeconds, maxSeconds)
	case s.AvailableMemory != "" && s.AvailableMemory != memory && s.AvailableMemory != "128M":
		return rest.Invalid("The simulator gives a function 128 MiB of memory, so serviceConfig.availableMemory can only be %s.", memory)
	case s.MaxInstanceCount < 0 || s.MaxInstanceCount > 1000:
		return rest.Invalid("serviceConfig.maxInstanceCount must be from 1 to 1000.")
	case s.Concurrency != 0 && s.Concurrency != 1:
		return rest.Invalid("The simulator runs one request at a time, so serviceConfig.maxInstanceRequestConcurrency can only be 1.")
	case s.IngressSettings != "" && s.IngressSettings != "ALLOW_ALL":
		return rest.Invalid("The simulator does not filter where requests come from, so serviceConfig.ingressSettings can only be ALLOW_ALL.")
	case s.AllTraffic != nil && !*s.AllTraffic:
		return rest.Invalid("The simulator keeps only the latest revision, so serviceConfig.allTrafficOnLatestRevision can only be true.")
	case len(s.EnvironmentVariables) > maxEnvironment:
		return rest.Invalid("A function has at most %d environment variables in the simulator.", maxEnvironment)
	}
	size := 0
	for name, value := range s.EnvironmentVariables {
		if size += len(name) + len(value); size > maxVariables {
			return rest.Invalid("The environment variables of a function are larger than the limit of the simulator, %d bytes.", maxVariables)
		}
		switch name {
		case "FUNCTION_TARGET", "FUNCTION_SIGNATURE_TYPE", "K_SERVICE", "K_REVISION", "K_CONFIGURATION", "PORT":
			return rest.Invalid("The environment variable %s is reserved.", name)
		}
		if !variable.MatchString(name) || strings.HasPrefix(name, "X_GOOGLE_") || strings.ContainsRune(value, 0) {
			return rest.Invalid("The name of an environment variable has letters, digits and underscores, does not begin with a digit and does not begin with X_GOOGLE_.")
		}
	}
	if t := &f.EventTrigger; f.receives() {
		if len(t.EventFilters) != 1 || t.EventFilters[0].Attribute != "bucket" || t.EventFilters[0].Operator != "" {
			return rest.Invalid("eventTrigger.eventFilters must have one filter, for the attribute bucket. The simulator delivers the events of Cloud Storage.")
		}
		t.RetryPolicy = cmp.Or(t.RetryPolicy, "RETRY_POLICY_DO_NOT_RETRY")
	} else {
		*t = eventTrigger{} // trigger alone is what the service said.
	}
	yes := true
	f.State, f.Environment = "ACTIVE", "GEN_2"
	s.TimeoutSeconds, s.AvailableMemory, s.Concurrency = cmp.Or(s.TimeoutSeconds, maxSeconds), memory, 1
	s.IngressSettings, s.AllTraffic = "ALLOW_ALL", &yes
	return nil
}

// receives reports whether the function gets events.
func (f *function) receives() bool {
	t := f.EventTrigger
	return t.EventType != "" || len(t.EventFilters) > 0 || t.TriggerRegion != "" || t.RetryPolicy != ""
}

// bind gives the function the trigger that its eventTrigger describes, in place
// of the one that it had.
func (e *Engine) bind(tx *sql.Tx, r *record) error {
	if err := e.config.Events.Unbind(tx, r.location, r.id); err != nil {
		return err
	}
	t := &r.EventTrigger
	if t.Trigger = ""; !r.receives() {
		return nil
	}
	t.TriggerRegion = cmp.Or(t.TriggerRegion, r.location)
	var err error
	t.Trigger, err = e.config.Events.Bind(tx, eventarc.Binding{Location: t.TriggerRegion, Bucket: t.EventFilters[0].Value, Type: t.EventType, At: r.location, Function: r.id, Once: t.RetryPolicy != "RETRY_POLICY_RETRY"})
	return err
}

func (e *Engine) name(location, id string) string {
	return e.region.Resource(location, "functions", id)
}

// load reads the functions of a location that where selects. code is the column
// of that name, or another expression when the caller does not need it.
func (e *Engine) load(tx *sql.Tx, location, code, where string, args ...any) ([]record, error) {
	rows, err := tx.Query("SELECT id, spec, "+code+", kind, entry, revision FROM gcp_cloudfunctions_functions WHERE project=? AND location=? AND "+where, append([]any{e.config.Project, location}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []record{}
	for rows.Next() {
		r := record{location: location}
		var spec string
		if err := rows.Scan(&r.id, &spec, &r.code, &r.kind, &r.entry, &r.revision); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(spec), &r.function); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

func (e *Engine) one(ctx context.Context, location, id string) (r record, err error) {
	err = e.region.Transact(ctx, func(tx *sql.Tx) error {
		r, err = e.find(tx, location, id)
		return err
	})
	return r, err
}

func (e *Engine) find(tx *sql.Tx, location, id string) (record, error) {
	found, err := e.load(tx, location, "code", "id=?", id)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("The function %s does not exist.", e.name(location, id))
	}
	if err != nil {
		return record{}, err
	}
	return found[0], nil
}

// deploy makes a revision of r: it reads the source when fresh says so, and
// lets the interpreter load the function. Nothing is stored yet.
func (e *Engine) deploy(ctx context.Context, r *record, fresh bool) error {
	if fresh {
		code, resolved, err := e.fetch(ctx, r.BuildConfig.Source.StorageSource)
		if err != nil {
			return err
		}
		r.code, r.BuildConfig.SourceProvenance.ResolvedStorageSource = code, resolved
	}
	r.revision++
	r.ServiceConfig.Revision = fmt.Sprintf("%s-%05d-%s", r.id, r.revision, regional.Hex(3))
	r.kind, r.entry = "http", ""
	if r.receives() {
		r.kind = "cloudevent" // Unless main.py says something else.
	}
	var found struct{ Kind, Name string }
	ctx, cancel := context.WithTimeout(ctx, e.answer)
	defer cancel()
	if err := e.run(ctx, r, map[string]any{"check": true}, &found); err != nil {
		var refused *refusal
		if errors.As(err, &refused) {
			return refused.deployment()
		}
		return err
	}
	if found.Kind != "http" && found.Kind != "cloudevent" || !entryPoint.MatchString(found.Name) {
		return rest.Invalid("The function could not be loaded.")
	}
	r.kind, r.entry = found.Kind, found.Name
	return nil
}

// save writes r in place of the function that before is, or as a new one.
func (e *Engine) save(tx *sql.Tx, r *record, before *record) error {
	spec, err := json.Marshal(r.function)
	if err != nil {
		return err
	}
	if before == nil {
		var exists bool
		var count int
		if err := tx.QueryRow("SELECT COUNT(*), TOTAL(location=? AND id=?)>0 FROM gcp_cloudfunctions_functions WHERE project=?", r.location, r.id, e.config.Project).Scan(&count, &exists); err != nil {
			return err
		}
		if exists {
			return rest.Exists("The function %s already exists.", r.Name)
		}
		if count >= maxFunctions {
			return rest.Exhausted("The simulator holds at most %d functions.", maxFunctions)
		}
		_, err = tx.Exec("INSERT INTO gcp_cloudfunctions_functions(project,location,id,spec,code,kind,entry,revision) VALUES(?,?,?,?,?,?,?,?)",
			e.config.Project, r.location, r.id, string(spec), r.code, r.kind, r.entry, r.revision)
		return err
	}
	now, err := e.find(tx, r.location, r.id)
	if err != nil {
		return err
	}
	if now.revision != before.revision || now.UpdateTime != before.UpdateTime || now.CreateTime != before.CreateTime {
		return &rest.Error{Code: 409, Status: "ABORTED", Message: "Another request changed the function at the same time."}
	}
	_, err = tx.Exec("UPDATE gcp_cloudfunctions_functions SET spec=?, code=?, kind=?, entry=?, revision=? WHERE project=? AND location=? AND id=?",
		string(spec), r.code, r.kind, r.entry, r.revision, e.config.Project, r.location, r.id)
	return err
}
