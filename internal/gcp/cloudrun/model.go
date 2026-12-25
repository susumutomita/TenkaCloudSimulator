package cloudrun

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxDescription = 512 // characters
	maxAnnotations = 64
	maxTexts       = 4 << 10 // bytes of annotations or of a client name
	maxEnvironment = 40
	maxVariables   = 6 << 10 // bytes of names and values
	maxSeconds     = 20      // of a request and of a task
	maxTargets     = 20
	maxInstances   = 1000
	memory         = "128Mi"
	processors     = "1000m"
)

// An enum reads the name or the number of a value. Clients send back what they
// read, so this holds for output as well.
type (
	ingress         string
	launchStage     string
	scalingMode     string
	allocation      string
	conditionState  string
	severity        string
	commonReason    string
	revisionReason  string
	executionReason string
	completion      string
)

func read[T ~string](into *T, raw []byte, member string, names ...string) error {
	name, err := regional.Enum(raw, member, names...)
	*into = T(name)
	return err
}

func (e *ingress) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "ingress", "INGRESS_TRAFFIC_UNSPECIFIED", ingressAll, "INGRESS_TRAFFIC_INTERNAL_ONLY", "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER", "INGRESS_TRAFFIC_NONE")
}

func (e *launchStage) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "launchStage", "LAUNCH_STAGE_UNSPECIFIED", "EARLY_ACCESS", "ALPHA", "BETA", generallyAvailable, "DEPRECATED", "UNIMPLEMENTED", "PRELAUNCH")
}

func (e *scalingMode) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "scaling.scalingMode", "SCALING_MODE_UNSPECIFIED", "AUTOMATIC", "MANUAL")
}

func (e *allocation) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "traffic.type", "TRAFFIC_TARGET_ALLOCATION_TYPE_UNSPECIFIED", toLatest, toRevision)
}

func (e *conditionState) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "condition.state", "STATE_UNSPECIFIED", "CONDITION_PENDING", "CONDITION_RECONCILING", failed, succeeded)
}

func (e *severity) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "condition.severity", "SEVERITY_UNSPECIFIED", "ERROR", "WARNING", "INFO")
}

func (e *commonReason) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "condition.reason", "COMMON_REASON_UNDEFINED", "UNKNOWN", "", "REVISION_FAILED")
}

func (e *revisionReason) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "condition.revisionReason", "REVISION_REASON_UNDEFINED", "PENDING", "RESERVE", "RETIRED", "RETIRING", "RECREATING", "HEALTH_CHECK_CONTAINER_ERROR")
}

func (e *executionReason) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "condition.executionReason", "EXECUTION_REASON_UNDEFINED", "JOB_STATUS_SERVICE_POLLING_ERROR", "NON_ZERO_EXIT_CODE", "CANCELLED", "CANCELLING", "DELETED")
}

func (e *completion) UnmarshalJSON(raw []byte) error {
	return read(e, raw, "completionStatus", "COMPLETION_STATUS_UNSPECIFIED", "EXECUTION_SUCCEEDED", "EXECUTION_FAILED", "EXECUTION_RUNNING", "EXECUTION_PENDING", "EXECUTION_CANCELLED")
}

const (
	ingressAll         = "INGRESS_TRAFFIC_ALL"
	generallyAvailable = "GA"
	toLatest           = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
	toRevision         = "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION"
	failed             = "CONDITION_FAILED"
	succeeded          = "CONDITION_SUCCEEDED"
	pending            = "CONDITION_PENDING"
	reconciling        = "CONDITION_RECONCILING"
)

// service is a google.cloud.run.v2.Service.
type service struct {
	Name                  string         `json:"name,omitempty"`
	Description           string         `json:"description,omitempty"`
	UID                   string         `json:"uid,omitempty"`
	Generation            jsonwire.Int64 `json:"generation,omitempty"`
	Labels                rest.Labels    `json:"labels,omitempty"`
	Annotations           rest.Texts     `json:"annotations,omitempty"`
	CreateTime            string         `json:"createTime,omitempty"`
	UpdateTime            string         `json:"updateTime,omitempty"`
	DeleteTime            string         `json:"deleteTime,omitempty"`
	Creator               string         `json:"creator,omitempty"`
	LastModifier          string         `json:"lastModifier,omitempty"`
	Client                string         `json:"client,omitempty"`
	ClientVersion         string         `json:"clientVersion,omitempty"`
	Ingress               ingress        `json:"ingress,omitempty"`
	LaunchStage           launchStage    `json:"launchStage,omitempty"`
	Template              template       `json:"template,omitzero"`
	Traffic               []target       `json:"traffic,omitempty"`
	Scaling               serviceScaling `json:"scaling,omitzero"`
	InvokerIAMDisabled    bool           `json:"invokerIamDisabled,omitempty"`
	DefaultURIDisabled    bool           `json:"defaultUriDisabled,omitempty"`
	URLs                  []string       `json:"urls,omitempty"`
	ObservedGeneration    jsonwire.Int64 `json:"observedGeneration,omitempty"`
	TerminalCondition     *condition     `json:"terminalCondition,omitempty"`
	Conditions            []condition    `json:"conditions,omitempty"`
	LatestReadyRevision   string         `json:"latestReadyRevision,omitempty"`
	LatestCreatedRevision string         `json:"latestCreatedRevision,omitempty"`
	TrafficStatuses       []targetStatus `json:"trafficStatuses,omitempty"`
	URI                   string         `json:"uri,omitempty"`
	Reconciling           bool           `json:"reconciling,omitempty"`
	ETag                  string         `json:"etag,omitempty"`
}

// serviceFields are what a patch can change.
var serviceFields = []string{"description", "labels", "annotations", "client", "clientVersion", "ingress", "launchStage", "template", "traffic", "scaling", "invokerIamDisabled", "defaultUriDisabled"}

type template struct {
	Revision      string        `json:"revision,omitempty"`
	Labels        rest.Labels   `json:"labels,omitempty"`
	Annotations   rest.Texts    `json:"annotations,omitempty"`
	Scaling       scaling       `json:"scaling,omitzero"`
	Timeout       rest.Duration `json:"timeout,omitempty"`
	Containers    []image       `json:"containers,omitempty"`
	Concurrency   int           `json:"maxInstanceRequestConcurrency,omitempty"`
	Client        string        `json:"client,omitempty"`
	ClientVersion string        `json:"clientVersion,omitempty"`
}

type serviceScaling struct {
	MinInstanceCount    int         `json:"minInstanceCount,omitempty"`
	MaxInstanceCount    int         `json:"maxInstanceCount,omitempty"`
	ScalingMode         scalingMode `json:"scalingMode,omitempty"`
	ManualInstanceCount int         `json:"manualInstanceCount,omitempty"`
}

type scaling struct {
	MinInstanceCount int `json:"minInstanceCount,omitempty"`
	MaxInstanceCount int `json:"maxInstanceCount,omitempty"`
}

// image is a Container.
type image struct {
	Name         string        `json:"name,omitempty"`
	Image        string        `json:"image,omitempty"`
	Command      []string      `json:"command,omitempty"`
	Args         []string      `json:"args,omitempty"`
	Env          []variable    `json:"env,omitempty"`
	Resources    resources     `json:"resources,omitzero"`
	Ports        []port        `json:"ports,omitempty"`
	BaseImageURI string        `json:"baseImageUri,omitempty"`
	SourceCode   sourceCode    `json:"sourceCode,omitzero"`
	VolumeMounts []volumeMount `json:"volumeMounts,omitempty"`
}

type variable struct {
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
}

type resources struct {
	Limits          rest.Texts `json:"limits,omitempty"`
	CPUIdle         *bool      `json:"cpuIdle,omitempty"`
	StartupCPUBoost bool       `json:"startupCpuBoost,omitempty"`
}

type port struct {
	Name          string `json:"name,omitempty"`
	ContainerPort int    `json:"containerPort,omitempty"`
}

type sourceCode struct {
	CloudStorageSource storageSource `json:"cloudStorageSource,omitzero"`
}

type storageSource struct {
	Bucket     string         `json:"bucket,omitempty"`
	Object     string         `json:"object,omitempty"`
	Generation jsonwire.Int64 `json:"generation,omitempty"`
}

type volumeMount struct {
	Name      string `json:"name,omitempty"`
	MountPath string `json:"mountPath,omitempty"`
}

type target struct {
	Type     allocation `json:"type,omitempty"`
	Revision string     `json:"revision,omitempty"`
	Percent  int        `json:"percent,omitempty"`
	Tag      string     `json:"tag,omitempty"`
}

type targetStatus struct {
	Type     allocation `json:"type,omitempty"`
	Revision string     `json:"revision,omitempty"`
	Percent  int        `json:"percent,omitempty"`
	Tag      string     `json:"tag,omitempty"`
	URI      string     `json:"uri,omitempty"`
}

type condition struct {
	Type               string          `json:"type,omitempty"`
	State              conditionState  `json:"state,omitempty"`
	Message            string          `json:"message,omitempty"`
	LastTransitionTime string          `json:"lastTransitionTime,omitempty"`
	Severity           severity        `json:"severity,omitempty"`
	Reason             commonReason    `json:"reason,omitempty"`
	RevisionReason     revisionReason  `json:"revisionReason,omitempty"`
	ExecutionReason    executionReason `json:"executionReason,omitempty"`
}

// revision is a google.cloud.run.v2.Revision. No request sends one.
type revision struct {
	Name               string         `json:"name"`
	UID                string         `json:"uid"`
	Generation         jsonwire.Int64 `json:"generation"`
	Labels             rest.Labels    `json:"labels,omitempty"`
	Annotations        rest.Texts     `json:"annotations,omitempty"`
	CreateTime         string         `json:"createTime"`
	UpdateTime         string         `json:"updateTime"`
	DeleteTime         string         `json:"deleteTime,omitempty"`
	LaunchStage        launchStage    `json:"launchStage,omitempty"`
	Service            string         `json:"service"`
	Scaling            scaling        `json:"scaling,omitzero"`
	Timeout            rest.Duration  `json:"timeout"`
	Containers         []image        `json:"containers"`
	Concurrency        int            `json:"maxInstanceRequestConcurrency"`
	Conditions         []condition    `json:"conditions"`
	ObservedGeneration jsonwire.Int64 `json:"observedGeneration"`
	Client             string         `json:"client,omitempty"`
	ClientVersion      string         `json:"clientVersion,omitempty"`
	Creator            string         `json:"creator,omitempty"`
	ETag               string         `json:"etag"`
}

const unknownMember = "The simulator runs a container's Python program in its own interpreter. It has no such setting for it."

var (
	longID       = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]$`)
	serviceID    = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,47}[a-z0-9])?$`)
	resourceID   = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	tagName      = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,44}[a-z0-9])?$`)
	pythonBase   = regexp.MustCompile(`^(?:(?:[a-z0-9-]{1,40}-docker\.pkg\.dev/serverless-runtimes/google-(?:22|24)(?:-full)?/runtimes/)?python312)$`)
	ownNamespace = regexp.MustCompile(`(?:^|\.)(?:run\.googleapis\.com|cloud\.googleapis\.com|serving\.knative\.dev|autoscaling\.knative\.dev)(?:/|$)`)
)

func validID(collection, id string) bool {
	switch collection {
	case "services":
		return len(id) < 50 && serviceID.MatchString(id)
	case "jobs":
		return len(id) < 64 && resourceID.MatchString(id)
	case "revisions", "executions", "tasks":
		return len(id) < 100 && longID.MatchString(id)
	case "operations":
		return regional.ValidOperation(id)
	}
	return false
}

// settle refuses what the simulator cannot do and fills in the defaults.
func (s *service) settle(id string) error {
	switch {
	case len(s.Description) > 4*maxDescription || utf8.RuneCountInString(s.Description) > maxDescription:
		return rest.Invalid("The description has more than %d characters.", maxDescription)
	case s.Ingress != "" && s.Ingress != ingressAll:
		return rest.Invalid("The simulator does not filter where requests come from, so ingress can only be %s.", ingressAll)
	case s.LaunchStage != "" && s.LaunchStage != generallyAvailable:
		return rest.Invalid("The simulator has no preview features, so launchStage can only be GA.")
	case s.InvokerIAMDisabled:
		return rest.Invalid("The simulator lets only the owner of the local project call a service, so invokerIamDisabled can only be false.")
	case s.Scaling.ScalingMode == "MANUAL" || s.Scaling.ManualInstanceCount != 0 || s.Scaling.MinInstanceCount != 0:
		return rest.Invalid("The simulator starts an instance for every request and keeps none, so scaling has no manualInstanceCount and no minInstanceCount.")
	case s.Scaling.MaxInstanceCount < 0 || s.Scaling.MaxInstanceCount > maxInstances:
		return rest.Invalid("scaling.maxInstanceCount must be from 1 to %d.", maxInstances)
	}
	if err := texts(s.Annotations, s.Client, s.ClientVersion); err != nil {
		return err
	}
	if err := ownLabels(s.Labels); err != nil {
		return err
	}
	if err := s.Template.settle(id); err != nil {
		return err
	}
	s.Ingress, s.LaunchStage = ingressAll, generallyAvailable
	return s.route(id)
}

// route checks the traffic. That the revisions exist is checked where they are read.
func (s *service) route(id string) error {
	if len(s.Traffic) == 0 {
		s.Traffic = []target{{Type: toLatest, Percent: 100}}
	}
	if len(s.Traffic) > maxTargets {
		return rest.Invalid("traffic has more than %d targets, the limit of the simulator.", maxTargets)
	}
	sum, tags := 0, map[string]bool{}
	for i := range s.Traffic {
		t := &s.Traffic[i]
		if t.Type == "" {
			t.Type = toLatest
			if t.Revision != "" {
				t.Type = toRevision
			}
		}
		// Clients that read a revision know it by its full name.
		if at := strings.LastIndexByte(t.Revision, '/'); at >= 0 {
			t.Revision = t.Revision[at+1:]
		}
		switch {
		case t.Type == toRevision && (len(t.Revision) > 63 || !resourceID.MatchString(t.Revision)):
			return rest.Invalid("traffic[%d].revision must name a revision of the service.", i)
		case t.Type == toLatest && t.Revision != "":
			return rest.Invalid("traffic[%d] is for the latest revision, so it cannot name one.", i)
		case t.Percent < 0 || t.Percent > 100:
			return rest.Invalid("traffic[%d].percent must be from 0 to 100.", i)
		case t.Tag != "" && (len(t.Tag) > 46 || !tagName.MatchString(t.Tag) || strings.Contains(t.Tag, tagEnd)):
			return rest.Invalid("traffic[%d].tag has lowercase letters, digits and single hyphens, begins with a letter and has at most 46 characters.", i)
		case tags[t.Tag]:
			return rest.Invalid("The tag %s is on two targets.", t.Tag)
		case t.Percent == 0 && t.Tag == "":
			return rest.Invalid("traffic[%d] needs a percent or a tag.", i)
		}
		if t.Tag != "" {
			tags[t.Tag] = true
		}
		sum += t.Percent
	}
	if sum != 100 {
		return rest.Invalid("The percents of traffic must sum to 100. They sum to %d.", sum)
	}
	return nil
}

func (t *template) settle(id string) error {
	switch {
	case t.Revision != "" && (len(t.Revision) > 63 || !resourceID.MatchString(t.Revision) || !strings.HasPrefix(t.Revision, id+"-")):
		return rest.Invalid("template.revision must begin with %s- and have at most 63 lowercase letters, digits and hyphens.", id)
	case t.Scaling.MinInstanceCount != 0:
		return rest.Invalid("The simulator starts an instance for every request and keeps none, so template.scaling.minInstanceCount can only be 0.")
	case t.Scaling.MaxInstanceCount < 0 || t.Scaling.MaxInstanceCount > maxInstances:
		return rest.Invalid("template.scaling.maxInstanceCount must be from 1 to %d.", maxInstances)
	case t.Concurrency < 0 || t.Concurrency > 1000:
		return rest.Invalid("template.maxInstanceRequestConcurrency must be from 1 to 1000.")
	case t.Timeout != 0 && (t.Timeout < rest.Duration(time.Second) || t.Timeout > rest.Duration(maxSeconds*time.Second)):
		return rest.Invalid("The simulator runs a request for at most %d seconds, so template.timeout can be from 1s to %ds.", maxSeconds, maxSeconds)
	case len(t.Containers) != 1:
		return rest.Invalid("template.containers must have one container. The simulator has no sidecars.")
	}
	if err := texts(t.Annotations, t.Client, t.ClientVersion); err != nil {
		return err
	}
	if err := ownLabels(t.Labels); err != nil {
		return err
	}
	c := &t.Containers[0]
	switch {
	case len(c.VolumeMounts) > 0:
		return rest.Invalid("template.containers[0].volumeMounts: the simulator mounts volumes only for jobs.")
	case len(c.Ports) > 1:
		return rest.Invalid("template.containers[0].ports can have one port.")
	case len(c.Ports) == 0:
		c.Ports = []port{{}}
	}
	p := &c.Ports[0]
	if p.Name = cmp.Or(p.Name, "http1"); p.Name != "http1" {
		return rest.Invalid("The simulator sends HTTP/1, so template.containers[0].ports[0].name can only be http1.")
	}
	if p.ContainerPort = cmp.Or(p.ContainerPort, 8080); p.ContainerPort < 1 || p.ContainerPort > 65535 {
		return rest.Invalid("template.containers[0].ports[0].containerPort must be from 1 to 65535.")
	}
	r := &c.Resources
	if r.CPUIdle == nil && (r.Limits != nil || r.StartupCPUBoost) || r.CPUIdle != nil && !*r.CPUIdle {
		return rest.Invalid("The simulator has no CPU outside of requests. Set template.containers[0].resources.cpuIdle to true: it is false when resources are given without it.")
	}
	if err := c.settle("template.containers[0]", "PORT", "K_SERVICE", "K_REVISION", "K_CONFIGURATION"); err != nil {
		return err
	}
	yes := true
	r.CPUIdle = &yes
	t.Timeout = cmp.Or(t.Timeout, rest.Duration(maxSeconds*time.Second))
	t.Concurrency = cmp.Or(t.Concurrency, 80)
	t.Scaling.MaxInstanceCount = cmp.Or(t.Scaling.MaxInstanceCount, 100)
	return nil
}

// settle checks what services and jobs have in common. reserved are the
// variables that Cloud Run sets.
func (c *image) settle(member string, reserved ...string) error {
	if c.Name != "" && (len(c.Name) > 63 || !resourceID.MatchString(c.Name)) {
		return rest.Invalid("%s.name must be a DNS label.", member)
	}
	size, seen := 0, map[string]bool{}
	if len(c.Env) > maxEnvironment {
		return rest.Invalid("%s.env has more than %d variables, the limit of the simulator.", member, maxEnvironment)
	}
	for _, v := range c.Env {
		if size += len(v.Name) + len(v.Value); size > maxVariables {
			return rest.Invalid("%s.env is larger than the limit of the simulator, %d bytes.", member, maxVariables)
		}
		switch {
		case !container.Variable(v.Name) || strings.HasPrefix(v.Name, "X_GOOGLE_") || strings.ContainsRune(v.Value, 0):
			return rest.Invalid("%s.env: the name of a variable has letters, digits, underscores, hyphens and dots and does not begin with a digit or X_GOOGLE_.", member)
		case slices.Contains(reserved, v.Name):
			return rest.Invalid("%s.env: Cloud Run sets %s itself.", member, v.Name)
		case seen[v.Name]:
			return rest.Invalid("%s.env has %.64s twice.", member, v.Name)
		}
		seen[v.Name] = true
	}
	for name, value := range c.Resources.Limits {
		switch {
		case name == "cpu" && (value == "1" || value == processors), name == "memory" && (value == memory || value == "128M"):
		case name == "cpu" || name == "memory":
			return rest.Invalid("%s.resources.limits: the simulator gives a container one CPU and 128 MiB, so cpu can only be 1 and memory %s.", member, memory)
		default:
			return rest.Invalid("%s.resources.limits: the simulator has only cpu and memory.", member)
		}
	}
	c.Resources.Limits = rest.Texts{"cpu": processors, "memory": memory}
	from := c.SourceCode.CloudStorageSource
	switch {
	case c.Image == "scratch":
		if len(c.BaseImageURI) > 255 || !pythonBase.MatchString(c.BaseImageURI) {
			return rest.Invalid("%s.baseImageUri: the simulator has the base image python312, in the form of its name or of ...-docker.pkg.dev/serverless-runtimes/google-24/runtimes/python312.", member)
		}
		if from == (storageSource{}) {
			return rest.Invalid("%s.sourceCode.cloudStorageSource is required with the image scratch. The simulator builds nothing.", member)
		}
	case !container.IsPython(c.Image):
		return rest.Invalid("%s.image: %s For source of your own, use the image scratch with baseImageUri and sourceCode.cloudStorageSource.", member, container.ImageRule)
	case c.BaseImageURI != "" || from != (storageSource{}):
		return rest.Invalid("%s: baseImageUri and sourceCode need the image scratch.", member)
	}
	if len(from.Bucket) > 222 || len(from.Object) > 1024 {
		return rest.Invalid("%s.sourceCode.cloudStorageSource is not the name of an object.", member)
	}
	_, err := c.program(member)
	return err
}

func (c *image) program(member string) (container.Program, error) {
	return container.Read(member+".command and args", slices.Concat(c.Command, c.Args))
}

func texts(annotations rest.Texts, more ...string) error {
	if len(annotations) > maxAnnotations {
		return rest.Invalid("annotations has more than %d entries.", maxAnnotations)
	}
	size := 0
	for _, text := range more {
		size += len(text)
	}
	for name, value := range annotations {
		if size += len(name) + len(value); size <= maxTexts && ownNamespace.MatchString(name) {
			return rest.Invalid("annotations: the v2 API does not take the namespaces of Google and Knative, such as run.googleapis.com. Use the fields of the resource.")
		}
	}
	if size > maxTexts {
		return rest.Invalid("The annotations, client and clientVersion are larger than the limit of the simulator, %d bytes.", maxTexts)
	}
	return nil
}

func ownLabels(labels rest.Labels) error {
	// The characters of a label leave out the dot of the namespaces of Google.
	size := 0
	for name, value := range labels {
		size += len(name) + len(value)
	}
	if size > maxTexts {
		return rest.Invalid("The labels are larger than the limit of the simulator, %d bytes.", maxTexts)
	}
	return nil
}

// environment is what the container finds, with the variables of Cloud Run.
func (c *image) environment(more map[string]string) map[string]string {
	for _, v := range c.Env {
		more[v.Name] = v.Value
	}
	return more
}

// host is the name of the server of a service, or of one of its tags.
func (e *Engine) host(location, id, tag string) string {
	if tag != "" {
		id = tag + tagEnd + id
	}
	return fmt.Sprintf("%s-%s.%s.run.app", id, e.config.ProjectNumber, location)
}

// tagEnd is between a tag and the name of a service.
const tagEnd = "---"
