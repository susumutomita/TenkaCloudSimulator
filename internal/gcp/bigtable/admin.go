package bigtable

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The IDs of the reference, with the lengths of the quotas page.
var (
	instanceID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,31}[a-z0-9]$`)
	clusterID  = regexp.MustCompile(`^[a-z][a-z0-9-]{5,39}$`)
	shortID    = regexp.MustCompile(`^[_a-zA-Z0-9][-_.a-zA-Z0-9]{0,49}$`) // of a table and an app profile
	labelKey   = regexp.MustCompile(`^[\p{Ll}\p{Lo}][\p{Ll}\p{Lo}\p{N}_-]{0,62}$`)
	labelValue = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$`)
)

// choose returns the value of an enumeration, or the first one if it is unset.
func choose(member, given string, values ...string) (string, error) {
	if given == "" || strings.HasSuffix(given, "_UNSPECIFIED") {
		return values[0], nil
	}
	if !slices.Contains(values, given) {
		return "", invalid(member + " must be " + strings.Join(values, " or ") + ".")
	}
	return given, nil
}

var snake = regexp.MustCompile(`_[a-z]`)

// change applies the fields that updateMask names. The API writes them as in
// JSON or as in the reference of its messages.
func change(mask string, fields map[string]func()) error {
	for _, field := range strings.Split(mask, ",") {
		set, known := fields[snake.ReplaceAllStringFunc(field, func(s string) string { return strings.ToUpper(s[1:]) })]
		if !known {
			return invalid(fmt.Sprintf("updateMask must name fields that the simulator changes here; %.64q is not one.", field))
		}
		set()
	}
	return nil
}

// instance is an Instance. The simulator serves the requests to its tables, so
// it is READY.
type instance struct {
	Name        string       `json:"name,omitempty"`
	DisplayName string       `json:"displayName"`
	State       string       `json:"state,omitempty"`
	Type        string       `json:"type"`
	Edition     string       `json:"edition"`
	Labels      byID[string] `json:"labels,omitempty"`
	CreateTime  string       `json:"createTime,omitempty"`
}

func (i instance) named(name string) any { i.Name, i.State = name, "READY"; return i }

func (i *instance) accept() (err error) {
	if strings.TrimSpace(i.DisplayName) == "" {
		return invalid("instance.displayName is required.")
	}
	if i.Type, err = choose("instance.type", i.Type, "PRODUCTION", "DEVELOPMENT"); err != nil {
		return err
	}
	if i.Edition, err = choose("instance.edition", i.Edition, "ENTERPRISE", "ENTERPRISE_PLUS"); err != nil {
		return err
	}
	if len(i.Labels) > 64 {
		return invalid("An instance has at most 64 labels.")
	}
	for key, value := range i.Labels {
		if !labelKey.MatchString(key) || !labelValue.MatchString(value) || len(key) >= 128 || len(value) >= 128 {
			return invalid(fmt.Sprintf("Label %.64q must have at most 63 lowercase letters, digits, underscores and hyphens in its key and value, less than 128 bytes in each, and a key that begins with a letter.", key))
		}
	}
	return nil
}

type createInstance struct {
	Parent     string        `json:"parent,omitempty"`
	InstanceID string        `json:"instanceId"`
	Instance   instance      `json:"instance"`
	Clusters   byID[cluster] `json:"clusters"`
}

func (e *Engine) createInstance(q *request, m createInstance) (any, error) {
	if err := same("parent", m.Parent, "projects/"+e.config.Project); err != nil {
		return nil, err
	}
	name := "instances/" + m.InstanceID
	switch i := &m.Instance; {
	case !instanceID.MatchString(m.InstanceID):
		return nil, invalid("instanceId must have 6 to 33 lowercase letters, digits and hyphens, begin with a letter and not end with a hyphen.")
	case i.State != "" || i.CreateTime != "":
		return nil, invalid("instance.state and instance.createTime are output only.")
	case len(m.Clusters) == 0:
		return nil, invalid("clusters must hold at least one cluster.")
	default:
		if err := same("instance.name", i.Name, e.full(name)); err != nil {
			return nil, err
		}
		if err := i.accept(); err != nil {
			return nil, err
		}
	}
	metadata := e.times(json.RawMessage(q.body))
	m.Instance.Name, m.Instance.CreateTime = "", e.stamp()
	var reply any
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		created, err := insert(e, tx, 0, name, m.Instance)
		if err != nil {
			return err
		}
		// The rule of the reference for the profile that Bigtable creates.
		first := appProfile{MultiCluster: &multiCluster{}, StandardIsolation: &isolation{}}
		for id, one := range m.Clusters {
			if _, err := e.addCluster(tx, created, id, one); err != nil {
				return err
			}
			if len(m.Clusters) == 1 {
				first.MultiCluster, first.SingleCluster = nil, &singleCluster{id, true}
			}
		}
		if err := e.acceptProfile(tx, created, &first); err != nil {
			return err
		}
		if _, err := insert(e, tx, created.seq, name+"/appProfiles/default", first); err != nil {
			return err
		}
		reply, err = finish(e, tx, created, "Instance", "CreateInstanceMetadata", metadata)
		return err
	})
	return reply, err
}

func (e *Engine) patchInstance(q *request, m instance) (any, error) {
	return patch(e, q, "Instance", "UpdateInstanceMetadata", func(tx *sql.Tx, stored *instance) error {
		if err := change(q.query.Get("updateMask"), map[string]func(){
			"displayName": func() { stored.DisplayName = m.DisplayName },
			"labels":      func() { stored.Labels = m.Labels },
			"edition":     func() { stored.Edition = m.Edition },
			"type": func() {
				if m.Type != "" && m.Type != "TYPE_UNSPECIFIED" { // Unspecified changes nothing.
					stored.Type = m.Type
				}
			},
		}); err != nil {
			return err
		}
		return stored.accept()
	})
}

// patch changes a stored resource and records the operation.
func patch[T message](e *Engine, q *request, kind, metadataKind string, work func(*sql.Tx, *T) error) (any, error) {
	var reply any
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := find[T](e, tx, q.name)
		if err != nil {
			return err
		}
		if err := work(tx, &r.spec); err != nil {
			return err
		}
		if err := update(tx, r); err != nil {
			return err
		}
		// Every update request holds its message beside updateMask.
		request := map[string]any{strings.ToLower(kind[:1]) + kind[1:]: json.RawMessage(q.body), "updateMask": q.query.Get("updateMask")}
		metadata := e.times(request)
		switch kind {
		case "AppProfile": // UpdateAppProfileMetadata has no members.
			metadata = map[string]any{}
		case "Table":
			delete(metadata, "originalRequest")
			metadata["name"], metadata["startTime"], metadata["endTime"] = e.full(r.name), metadata["requestTime"], metadata["finishTime"]
		}
		reply, err = finish(e, tx, r, kind, metadataKind, metadata)
		return err
	})
	return reply, err
}

func (e *Engine) deleteInstance(q *request) (any, error) {
	return map[string]any{}, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := find[instance](e, tx, q.name)
		if err != nil {
			return err
		}
		tables, err := list[table](e, tx, "tables", r.seq, "", maxStored["tables"])
		if err != nil {
			return err
		}
		for _, t := range tables {
			if err := t.spec.deletable(e.full(t.name)); err != nil {
				return err
			}
		}
		return remove(tx, r)
	})
}

// cluster is a Cluster. It has no nodes here: serveNodes and the autoscaling
// configuration are what the caller asked for. READY says that the simulator
// serves the requests that an app profile routes to it.
type cluster struct {
	Name               string         `json:"name,omitempty"`
	Location           string         `json:"location"`
	State              string         `json:"state,omitempty"`
	ServeNodes         int32          `json:"serveNodes,omitempty"`
	NodeScalingFactor  string         `json:"nodeScalingFactor"`
	ClusterConfig      *clusterConfig `json:"clusterConfig,omitempty"`
	DefaultStorageType string         `json:"defaultStorageType"`
}

type clusterConfig struct {
	Autoscaling *autoscaling `json:"clusterAutoscalingConfig,omitempty"`
}

type autoscaling struct {
	Limits struct {
		Min int32 `json:"minServeNodes"`
		Max int32 `json:"maxServeNodes"`
	} `json:"autoscalingLimits"`
	Targets struct {
		CPU     int32 `json:"cpuUtilizationPercent"`
		Storage int32 `json:"storageUtilizationGibPerNode"`
	} `json:"autoscalingTargets"`
}

func (c cluster) named(name string) any { c.Name, c.State = name, "READY"; return c }

func (c *cluster) accept(e *Engine) (err error) {
	if zone, zonal := strings.CutPrefix(c.Location, "projects/"+e.config.Project+"/locations/"); !zonal || !slices.Contains(e.config.Zones, zone) {
		return invalid("cluster.location must be projects/" + e.config.Project + "/locations/ZONE with one of the zones " + strings.Join(e.config.Zones, ", ") + ".")
	}
	if c.DefaultStorageType, err = choose("cluster.defaultStorageType", c.DefaultStorageType, "SSD", "HDD"); err != nil {
		return err
	}
	if c.NodeScalingFactor, err = choose("cluster.nodeScalingFactor", c.NodeScalingFactor, "NODE_SCALING_FACTOR_1X", "NODE_SCALING_FACTOR_2X"); err != nil {
		return err
	}
	nodes := []int32{c.ServeNodes}
	if c.ClusterConfig != nil && c.ClusterConfig.Autoscaling == nil {
		c.ClusterConfig = nil
	}
	if c.ClusterConfig != nil {
		limits, targets := c.ClusterConfig.Autoscaling.Limits, &c.ClusterConfig.Autoscaling.Targets
		low, high := int32(2560), int32(5120)
		if c.DefaultStorageType == "HDD" {
			low, high = 8192, 16384
		}
		if targets.Storage == 0 {
			targets.Storage = low
		}
		switch nodes = append(nodes, limits.Min, limits.Max); {
		case c.ServeNodes != 0:
			return invalid("A cluster has serveNodes or clusterConfig.clusterAutoscalingConfig, not both.")
		case limits.Min < 1 || limits.Max < limits.Min || int64(limits.Max) > 10*int64(limits.Min):
			return invalid("autoscalingLimits must have minServeNodes of at least 1 and maxServeNodes from that to ten times that.")
		case targets.CPU < 10 || targets.CPU > 80:
			return invalid("cpuUtilizationPercent must be from 10 to 80.")
		case targets.Storage < low || targets.Storage > high:
			return invalid(fmt.Sprintf("storageUtilizationGibPerNode must be from %d to %d for this storage type.", low, high))
		}
	}
	for _, count := range nodes {
		if count < 0 || c.NodeScalingFactor == "NODE_SCALING_FACTOR_2X" && count%2 != 0 {
			return invalid("Node counts cannot be negative, and must be even with NODE_SCALING_FACTOR_2X.")
		}
	}
	return nil
}

// addCluster stores a cluster of an instance.
func (e *Engine) addCluster(tx *sql.Tx, parent resource[instance], id string, c cluster) (resource[cluster], error) {
	name := parent.name + "/clusters/" + id
	if !clusterID.MatchString(id) {
		return resource[cluster]{}, invalid("A cluster ID must have 6 to 40 lowercase letters, digits and hyphens and begin with a letter.")
	}
	if c.State != "" {
		return resource[cluster]{}, invalid("cluster.state is output only.")
	}
	if err := same("cluster.name", c.Name, e.full(name)); err != nil {
		return resource[cluster]{}, err
	}
	if err := c.accept(e); err != nil {
		return resource[cluster]{}, err
	}
	others, err := list[cluster](e, tx, "clusters", parent.seq, "", maxStored["clusters"])
	if err != nil {
		return resource[cluster]{}, err
	}
	for _, other := range others {
		if other.spec.Location == c.Location && other.name != name {
			return resource[cluster]{}, invalid("A zone can hold one cluster of an instance; " + c.Location + " has one.")
		}
	}
	c.Name = ""
	return insert(e, tx, parent.seq, name, c)
}

func (e *Engine) createCluster(q *request, m cluster) (any, error) {
	metadata := e.times(map[string]any{"parent": e.full(q.name), "clusterId": q.query.Get("clusterId"), "cluster": json.RawMessage(q.body)})
	var reply any
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		parent, err := find[instance](e, tx, q.name)
		if err != nil {
			return err
		}
		created, err := e.addCluster(tx, parent, q.query.Get("clusterId"), m)
		if err != nil {
			return err
		}
		reply, err = finish(e, tx, created, "Cluster", "CreateClusterMetadata", metadata)
		return err
	})
	return reply, err
}

func (e *Engine) patchCluster(q *request, m cluster) (any, error) {
	return patch(e, q, "Cluster", "PartialUpdateClusterMetadata", func(tx *sql.Tx, stored *cluster) error {
		scaled := func() { stored.ClusterConfig = m.ClusterConfig }
		counted := false
		if err := change(q.query.Get("updateMask"), map[string]func(){
			"serveNodes": func() { counted = true }, "clusterConfig": scaled, "clusterConfig.clusterAutoscalingConfig": scaled,
		}); err != nil {
			return err
		}
		automatic := stored.ClusterConfig != nil && stored.ClusterConfig.Autoscaling != nil
		switch given := m.ClusterConfig != nil && m.ClusterConfig.Autoscaling != nil; {
		case automatic && counted && given && m.ServeNodes != 0:
			return invalid("An update cannot set both serveNodes and clusterAutoscalingConfig.")
		case automatic:
			stored.ServeNodes = 0 // The reference ignores a count while autoscaling is on.
		case counted:
			stored.ServeNodes = m.ServeNodes
		case stored.ServeNodes == 0:
			return invalid("Set serveNodes in the update that turns autoscaling off.")
		}
		return stored.accept(e)
	})
}

func (e *Engine) deleteCluster(q *request) (any, error) {
	return map[string]any{}, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := find[cluster](e, tx, q.name)
		if err != nil {
			return err
		}
		owner, id, _ := strings.Cut(q.name, "/clusters/")
		parent, err := find[instance](e, tx, owner)
		if err != nil {
			return err
		}
		clusters, err := list[cluster](e, tx, "clusters", parent.seq, "", maxStored["clusters"])
		if err != nil {
			return err
		}
		if len(clusters) == 1 {
			return failedPrecondition("The last cluster of an instance cannot be deleted.")
		}
		profiles, err := list[appProfile](e, tx, "appProfiles", parent.seq, "", maxStored["appProfiles"])
		if err != nil {
			return err
		}
		for _, p := range profiles {
			if slices.Contains(p.spec.clusters(), id) {
				return failedPrecondition("App profile " + e.full(p.name) + " routes to the cluster. Change or delete the app profile first.")
			}
		}
		return remove(tx, r)
	})
}

// appProfile is an AppProfile. It decides which data requests are allowed.
type appProfile struct {
	Name              string         `json:"name,omitempty"`
	Etag              string         `json:"etag,omitempty"`
	Description       string         `json:"description,omitempty"`
	SingleCluster     *singleCluster `json:"singleClusterRouting,omitempty"`
	MultiCluster      *multiCluster  `json:"multiClusterRoutingUseAny,omitempty"`
	StandardIsolation *isolation     `json:"standardIsolation,omitempty"`
}

type singleCluster struct {
	ClusterID                string `json:"clusterId"`
	AllowTransactionalWrites bool   `json:"allowTransactionalWrites"`
}

type multiCluster struct {
	ClusterIDs []string `json:"clusterIds,omitempty"`
}

type isolation struct {
	Priority string `json:"priority"`
}

func (p appProfile) named(name string) any { p.Name = name; return p }

// clusters are the clusters that the profile names.
func (p *appProfile) clusters() []string {
	if p.SingleCluster != nil {
		return []string{p.SingleCluster.ClusterID}
	}
	return p.MultiCluster.ClusterIDs
}

// acceptProfile checks a profile of an instance and gives it a new etag.
func (e *Engine) acceptProfile(tx *sql.Tx, parent resource[instance], p *appProfile) (err error) {
	if (p.SingleCluster == nil) == (p.MultiCluster == nil) {
		return invalid("An app profile must have either singleClusterRouting or multiClusterRoutingUseAny.")
	}
	for _, id := range p.clusters() {
		if _, err := find[cluster](e, tx, parent.name+"/clusters/"+id); err != nil {
			return err
		}
	}
	if p.StandardIsolation == nil {
		p.StandardIsolation = &isolation{}
	}
	p.Name, p.Etag = "", rand.Text()
	p.StandardIsolation.Priority, err = choose("standardIsolation.priority", p.StandardIsolation.Priority, "PRIORITY_HIGH", "PRIORITY_MEDIUM", "PRIORITY_LOW")
	return err
}

func (e *Engine) createAppProfile(q *request, m appProfile) (any, error) {
	id := q.query.Get("appProfileId")
	if !shortID.MatchString(id) {
		return nil, invalid("appProfileId must have 1 to 50 letters, digits, underscores, hyphens and dots and begin with a letter, digit or underscore.")
	}
	name := q.name + "/appProfiles/" + id
	if err := same("appProfile.name", m.Name, e.full(name)); err != nil {
		return nil, err
	}
	var created resource[appProfile]
	err := e.transact(q.ctx, func(tx *sql.Tx) error {
		parent, err := find[instance](e, tx, q.name)
		if err != nil {
			return err
		}
		if err := e.acceptProfile(tx, parent, &m); err != nil {
			return err
		}
		created, err = insert(e, tx, parent.seq, name, m)
		return err
	})
	return created.spec.named(e.full(name)), err
}

func (e *Engine) listAppProfiles(q *request) (any, error) {
	p, err := q.page("appProfiles")
	if err != nil {
		return nil, err
	}
	return listPage[appProfile](e, q, "appProfiles", p)
}

func (e *Engine) patchAppProfile(q *request, m appProfile) (any, error) {
	return patch(e, q, "AppProfile", "UpdateAppProfileMetadata", func(tx *sql.Tx, stored *appProfile) error {
		if m.Etag != "" && m.Etag != stored.Etag {
			return &apiError{code{10, 409, "ABORTED"}, "The etag is not the current one: the app profile has changed."}
		}
		routing := func() { stored.SingleCluster, stored.MultiCluster = m.SingleCluster, m.MultiCluster }
		mask := q.query.Get("updateMask")
		if mask == "" { // Without a mask every field is replaced.
			mask = "description,standardIsolation,singleClusterRouting"
		}
		if err := change(mask, map[string]func(){
			"description":               func() { stored.Description = m.Description },
			"etag":                      func() {},
			"singleClusterRouting":      routing,
			"multiClusterRoutingUseAny": routing,
			"standardIsolation":         func() { stored.StandardIsolation = m.StandardIsolation },
		}); err != nil {
			return err
		}
		owner, _, _ := strings.Cut(q.name, "/appProfiles/")
		parent, err := find[instance](e, tx, owner)
		if err != nil {
			return err
		}
		return e.acceptProfile(tx, parent, stored)
	})
}

func (e *Engine) deleteAppProfile(q *request) (any, error) {
	return map[string]any{}, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := find[appProfile](e, tx, q.name)
		if err != nil {
			return err
		}
		if strings.HasSuffix(q.name, "/default") {
			return failedPrecondition("The default app profile cannot be deleted.")
		}
		return remove(tx, r)
	})
}
