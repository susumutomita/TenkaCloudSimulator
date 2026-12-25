package monitoring

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxDescriptors = 500 // local bounds, but for the next three
	maxLabels      = 30
	maxLabelKey    = 100
	maxLabelValue  = 1024
	maxText        = 8 << 10 // bytes of a description, a name or a unit
	active         = 25 * time.Hour
)

var (
	typeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,199}$`)
	userType = regexp.MustCompile(`^(custom|external|workload)\.googleapis\.com/[A-Za-z0-9_./-]+$`)
	labelKey = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)
)

type (
	metricKind  string
	valueType   string
	labelType   string
	launchStage string
)

var (
	kinds      = []string{"METRIC_KIND_UNSPECIFIED", "GAUGE", "DELTA", "CUMULATIVE"}
	valueTypes = []string{"VALUE_TYPE_UNSPECIFIED", "BOOL", "INT64", "DOUBLE", "STRING", "DISTRIBUTION", "MONEY"}
	labelTypes = []string{"STRING", "BOOL", "INT64"}
	stages     = []string{"LAUNCH_STAGE_UNSPECIFIED", "EARLY_ACCESS", "ALPHA", "BETA", "GA", "DEPRECATED", "UNIMPLEMENTED", "PRELAUNCH"}
)

// readEnum reads an enum value, and leaves the first one, which is the default,
// as an empty text.
func readEnum[T ~string](to *T, raw []byte, member string, names []string) error {
	name, err := rest.Enum(raw, member, names)
	if *to = T(name); name == names[0] {
		*to = ""
	}
	return err
}

func (k *metricKind) UnmarshalJSON(raw []byte) error { return readEnum(k, raw, "metricKind", kinds) }
func (t *valueType) UnmarshalJSON(raw []byte) error {
	return readEnum(t, raw, "valueType", valueTypes)
}
func (t *labelType) UnmarshalJSON(raw []byte) error {
	return readEnum(t, raw, "valueType", labelTypes)
}
func (s *launchStage) UnmarshalJSON(raw []byte) error {
	return readEnum(s, raw, "launchStage", stages)
}

type label struct {
	Key         string    `json:"key"`
	ValueType   labelType `json:"valueType,omitempty"`
	Description string    `json:"description,omitempty"`
}

// descriptor is a MetricDescriptor message.
type descriptor struct {
	Name        string      `json:"name"`
	Type        string      `json:"type"`
	Labels      []label     `json:"labels,omitempty"`
	MetricKind  metricKind  `json:"metricKind"`
	ValueType   valueType   `json:"valueType"`
	Unit        string      `json:"unit,omitempty"`
	Description string      `json:"description,omitempty"`
	DisplayName string      `json:"displayName,omitempty"`
	LaunchStage launchStage `json:"launchStage,omitempty"`
	Metadata    *struct {
		LaunchStage  launchStage    `json:"launchStage,omitempty"`
		SamplePeriod *rest.Duration `json:"samplePeriod,omitempty"`
		IngestDelay  *rest.Duration `json:"ingestDelay,omitempty"`
		Levels       []string       `json:"timeSeriesResourceHierarchyLevel,omitempty"`
	} `json:"metadata,omitempty"`
	Resources []string `json:"monitoredResourceTypes,omitempty"` // read-only
}

// check checks a descriptor, or one that the first points of a metric imply.
func (d *descriptor) check() error {
	switch {
	case !typeName.MatchString(d.Type) || !userType.MatchString(d.Type):
		return rest.Invalid("The type of a user-defined metric must begin with custom.googleapis.com/, external.googleapis.com/ or workload.googleapis.com/ and have at most 200 letters, digits, slashes, underscores, hyphens and periods.")
	case d.MetricKind != "GAUGE" && d.MetricKind != "CUMULATIVE":
		return rest.Invalid("The metricKind of a user-defined metric must be GAUGE or CUMULATIVE.")
	case d.ValueType != "INT64" && d.ValueType != "DOUBLE" && d.ValueType != "DISTRIBUTION" && !(d.ValueType == "BOOL" && d.MetricKind == "GAUGE"):
		return rest.Invalid("The valueType of a user-defined metric must be INT64, DOUBLE, DISTRIBUTION or, for the metricKind GAUGE, BOOL.")
	case len(d.Labels) > maxLabels:
		return rest.Invalid("A metric can have at most %d labels.", maxLabels)
	case len(d.Unit) > maxText || len(d.Description) > maxText || len(d.DisplayName) > maxText || d.Metadata != nil && len(d.Metadata.Levels) > 3:
		return rest.Invalid("A text of the descriptor is longer than %d bytes, or its metadata has too many levels.", maxText)
	}
	seen := map[string]bool{}
	for _, l := range d.Labels {
		if len(l.Key) > maxLabelKey || !labelKey.MatchString(l.Key) || seen[l.Key] || len(l.Description) > maxText {
			return rest.Invalid("The key of each label must be different, begin with a letter and have at most %d letters, digits and underscores.", maxLabelKey)
		}
		seen[l.Key] = true
	}
	return nil
}

func (e *Engine) createDescriptor(q *rest.Request) (any, error) {
	d := &descriptor{}
	if err := q.Decode("MetricDescriptor", unread, d); err != nil {
		return nil, err
	}
	if err := d.check(); err != nil {
		return nil, err
	}
	d.Resources = nil
	return d, e.inside(q.Context, func(tx *sql.Tx) error {
		old, err := e.descriptor(tx, d.Type)
		if err != nil {
			return err
		}
		if old != nil {
			if old.MetricKind != d.MetricKind || old.ValueType != d.ValueType {
				return rest.Invalid("The metric exists with the metricKind %s and the valueType %s, which cannot change.", old.MetricKind, old.ValueType)
			}
			for _, l := range old.Labels { // labels are never removed
				if !d.has(l.Key) {
					d.Labels = append(d.Labels, l)
				}
			}
			if err := d.check(); err != nil {
				return err
			}
		}
		return e.keep(tx, d, old == nil)
	})
}

func (d *descriptor) has(key string) bool {
	return slices.ContainsFunc(d.Labels, func(l label) bool { return l.Key == key })
}

// descriptor returns the descriptor of a type, nil if there is none.
func (e *Engine) descriptor(tx *sql.Tx, name string) (*descriptor, error) {
	var raw []byte
	err := tx.QueryRow("SELECT document FROM gcp_metric_descriptors WHERE project=? AND type=?", e.api.Config.Project, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := &descriptor{}
	return d, json.Unmarshal(raw, d)
}

// keep stores a descriptor.
func (e *Engine) keep(tx *sql.Tx, d *descriptor, isNew bool) error {
	if isNew {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM gcp_metric_descriptors WHERE project=?", e.api.Config.Project).Scan(&n); err != nil {
			return err
		}
		if n >= maxDescriptors {
			return rest.Exhausted("The simulator stores at most %d metric descriptors. Delete one.", maxDescriptors)
		}
	}
	d.Name = "projects/" + e.api.Config.Project + "/metricDescriptors/" + d.Type
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_metric_descriptors(project, type, document) VALUES(?,?,?) ON CONFLICT(project, type) DO UPDATE SET document=excluded.document", e.api.Config.Project, d.Type, raw)
	return err
}

func (e *Engine) getDescriptor(q *rest.Request) (any, error) {
	var d *descriptor
	err := e.inside(q.Context, func(tx *sql.Tx) (err error) {
		if d, err = e.descriptor(tx, q.IDs[0]); err == nil && d == nil {
			err = noMetric(q.IDs[0])
		}
		return err
	})
	return d, err
}

func noMetric(name string) error {
	return rest.NotFound("There is no metric of the type %s. The simulator has only the user-defined metrics that were created or written here.", name)
}

// deleteDescriptor deletes a descriptor with the time series of its metric.
func (e *Engine) deleteDescriptor(q *rest.Request) (any, error) {
	return struct{}{}, e.inside(q.Context, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(q.Context, "DELETE FROM gcp_metric_descriptors WHERE project=? AND type=?", e.api.Config.Project, q.IDs[0])
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n > 0 {
			return err
		}
		return noMetric(q.IDs[0])
	})
}

func (e *Engine) listDescriptors(q *rest.Request) (any, error) {
	recent, all := int64(0), []*descriptor{}
	if text := q.Query.Get("activeOnly"); text != "" {
		only, err := strconv.ParseBool(text)
		if err != nil {
			return nil, rest.Invalid("activeOnly must be true or false.")
		}
		if only {
			recent = q.Now.Add(-active).UnixMicro()
		}
	}
	filter, err := parse(q.Query.Get("filter"), "project", "metric.type")
	if err != nil {
		return nil, err
	}
	if err := e.inside(q.Context, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.Context, `SELECT document FROM gcp_metric_descriptors d WHERE project=?1 AND (?2=0 OR EXISTS
			(SELECT 1 FROM gcp_metric_series s WHERE s.project=d.project AND s.type=d.type AND s.ended>=?2)) ORDER BY type`, e.api.Config.Project, recent)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			d := &descriptor{}
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, d); err != nil {
				return err
			}
			all = append(all, d)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	b, cancel := budget.New(q.Context)
	defer cancel()
	found := []*descriptor{}
	for _, d := range all {
		selected, err := e.selects(b, filter, &identity{Metric: d.Type})
		if err != nil {
			return nil, err
		}
		if selected {
			found = append(found, d)
		}
	}
	return rest.List(q, "metricDescriptors", maxDescriptors, found, func(d *descriptor) string { return d.Type })
}

// monitored is a MonitoredResourceDescriptor message.
type monitored struct {
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	DisplayName string  `json:"displayName"`
	Labels      []label `json:"labels"`
	LaunchStage string  `json:"launchStage"`
}

// monitoredTypes are the resources that points of user-defined metrics can
// have, with their names and labels, in alphabetical order. All have the label
// project_id as well.
var monitoredTypes = [][3]string{
	{"aws_ec2_instance", "Amazon EC2 Instance", "instance_id region aws_account"},
	{"dataflow_job", "Dataflow Job", "job_name region"},
	{"gae_instance", "GAE Instance", "module_id version_id instance_id location"},
	{"gce_instance", "VM Instance", "instance_id zone"},
	{"generic_node", "Generic Node", "location namespace node_id"},
	{"generic_task", "Generic Task", "location namespace job task_id"},
	{"gke_container", "GKE Container", "cluster_name namespace_id instance_id pod_id container_name zone"},
	{"global", "Global", ""},
	{"k8s_cluster", "Kubernetes Cluster", "location cluster_name"},
	{"k8s_container", "Kubernetes Container", "location cluster_name namespace_name pod_name container_name"},
	{"k8s_node", "Kubernetes Node", "location cluster_name node_name"},
	{"k8s_pod", "Kubernetes Pod", "location cluster_name namespace_name pod_name"},
}

// resourceLabels returns the labels of a type of resource, nil if there is no
// such type.
func resourceLabels(name string) []string {
	for _, t := range monitoredTypes {
		if t[0] == name {
			return append([]string{"project_id"}, strings.Fields(t[2])...)
		}
	}
	return nil
}

func (e *Engine) monitored() []*monitored {
	all := []*monitored{}
	for _, t := range monitoredTypes {
		m := &monitored{Name: "projects/" + e.api.Config.Project + "/monitoredResourceDescriptors/" + t[0], Type: t[0], DisplayName: t[1], LaunchStage: "GA"}
		for _, key := range resourceLabels(t[0]) {
			m.Labels = append(m.Labels, label{Key: key})
		}
		all = append(all, m)
	}
	return all
}

func (e *Engine) getResource(q *rest.Request) (any, error) {
	for _, m := range e.monitored() {
		if m.Type == q.IDs[0] {
			return m, nil
		}
	}
	return nil, rest.NotFound("The simulator has no monitored resource of the type %s. It has those of user-defined metrics.", q.IDs[0])
}

func (e *Engine) listResources(q *rest.Request) (any, error) {
	filter, err := parse(q.Query.Get("filter"), "resource.type", "resource.labels")
	if err != nil {
		return nil, err
	}
	b, cancel := budget.New(q.Context)
	defer cancel()
	found := []*monitored{}
	for _, m := range e.monitored() {
		id := &identity{Resource: m.Type, ResourceLabels: rest.Texts{}}
		for _, l := range m.Labels {
			id.ResourceLabels[l.Key] = ""
		}
		selected, err := e.selects(b, filter, id)
		if err != nil {
			return nil, err
		}
		if selected {
			found = append(found, m)
		}
	}
	return rest.List(q, "resourceDescriptors", len(monitoredTypes), found, func(m *monitored) string { return m.Type })
}
