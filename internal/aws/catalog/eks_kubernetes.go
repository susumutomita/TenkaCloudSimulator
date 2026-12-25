package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Every ACTIVE cluster answers a small part of the Kubernetes API at
// /_eks/{region}/{cluster}: discovery, namespaces and Pods. This file has the
// request: who calls, what an access policy allows, and the answer. The Pods
// are in eks_pods.go. A deleted cluster takes its namespaces with it, and a
// deleted namespace its Pods.
const eksKubernetesSchema = `
CREATE TABLE IF NOT EXISTS aws_eks_namespaces(
 cluster TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL, document TEXT NOT NULL, PRIMARY KEY(cluster, name));
CREATE TABLE IF NOT EXISTS aws_eks_pods(
 uid TEXT PRIMARY KEY, seq INTEGER NOT NULL UNIQUE,
 cluster TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL,
 profile TEXT, phase TEXT NOT NULL, document TEXT NOT NULL, log BLOB,
 UNIQUE(cluster, namespace, name),
 FOREIGN KEY(cluster, namespace) REFERENCES aws_eks_namespaces(cluster, name) ON DELETE CASCADE);`

const (
	// KubernetesPath is where the Kubernetes APIs of the clusters are.
	KubernetesPath = "/_eks/"
	// Limits of the simulator.
	kubeBodyBytes     = 32 << 10
	kubeNamespaces    = 50  // of one cluster, with the four that Kubernetes has itself
	kubeAllNamespaces = 300 // of all clusters, without those four
	kubeLabels        = 50  // of one object
	kubeTermsMax      = 50  // of one selector
)

// kubeSystemNamespaces are in every Kubernetes cluster from its start.
var kubeSystemNamespaces = []string{"default", "kube-node-lease", "kube-public", "kube-system"}

// KubernetesCaller is an IAM principal whose token for one cluster was verified.
type KubernetesCaller struct{ Region, Cluster, Principal, Session string }

type kubeCallerKey struct{}

// WithKubernetesCaller marks a request to the Kubernetes API of a cluster as
// authenticated. ServeKubernetes trusts nothing else.
func WithKubernetesCaller(ctx context.Context, caller KubernetesCaller) context.Context {
	return context.WithValue(ctx, kubeCallerKey{}, caller)
}

// KubernetesCluster reads the Region and the cluster of a path under
// KubernetesPath, and what follows them.
func KubernetesCluster(path string) (region, cluster, rest string, ok bool) {
	path, ok = strings.CutPrefix(path, KubernetesPath)
	region, path, _ = strings.Cut(path, "/")
	cluster, rest, _ = strings.Cut(path, "/")
	return region, cluster, rest, ok && region != "" && cluster != ""
}

// kubeFailure is the Status that Kubernetes answers a refused request with.
type kubeFailure struct {
	code            int
	reason, message string
	causes          []kubeCause
}

type kubeCause struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Field   string `json:"field"`
}

func (f *kubeFailure) Error() string { return f.message }

func kubeRefuse(code int, reason, format string, args ...any) *kubeFailure {
	return &kubeFailure{code: code, reason: reason, message: fmt.Sprintf(format, args...)}
}

func kubeBad(format string, args ...any) *kubeFailure {
	return kubeRefuse(http.StatusBadRequest, "BadRequest", format, args...)
}

func kubeMissing(resource, name string) *kubeFailure {
	return kubeRefuse(http.StatusNotFound, "NotFound", "%s %q not found", resource, name)
}

// errKubeUnknown is the refusal of a request without a token that names a
// principal with an access entry. It does not tell which of these is missing.
var errKubeUnknown = kubeRefuse(http.StatusUnauthorized, "Unauthorized", "Unauthorized")

// RefuseKubernetes answers a request that has no valid token for the cluster.
func RefuseKubernetes(w http.ResponseWriter) { kubeFail(w, errKubeUnknown) }

func kubeFail(w http.ResponseWriter, err error) {
	var f *kubeFailure
	if !errors.As(err, &f) {
		log.Printf("The Kubernetes API of a cluster failed: %v", err)
		f = kubeRefuse(http.StatusInternalServerError, "InternalError", "Internal error occurred: the simulator could not read or store its state.")
	}
	status := map[string]any{"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{}, "status": "Failure",
		"message": f.message, "reason": f.reason, "code": f.code}
	if len(f.causes) != 0 {
		status["details"] = map[string]any{"causes": f.causes}
	}
	kubeWrite(w, f.code, status)
}

func kubeWrite(w http.ResponseWriter, code int, answer any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(answer)
}

// kubeText is an answer that is not JSON, the output of a container.
type kubeText []byte

// kubeTarget is what a path under /api/v1 names.
type kubeTarget struct{ resource, namespace, name string }

var kubePath = regexp.MustCompile(`^(?:pods|namespaces(?:/([^/]+)(?:/(pods)(?:/([^/]+)(/log|/status)?)?)?)?)$`)

// kubeTargetOf reads /namespaces, /pods and what is below them. The namespace of
// a request for one namespace is that namespace, as in Kubernetes. A name that no
// object can have is no target: names are matched against patterns while the
// request holds the database, so they are never long.
func kubeTargetOf(path string) (t kubeTarget, ok bool) {
	part := kubePath.FindStringSubmatch(path)
	switch {
	case part == nil, part[1] != "" && !kubeLabelName.MatchString(part[1]), part[3] != "" && !kubePodName(part[3]):
		return t, false
	case path == "pods":
		return kubeTarget{resource: "pods"}, true
	case part[2] == "":
		return kubeTarget{resource: "namespaces", namespace: part[1], name: part[1]}, true
	}
	return kubeTarget{resource: "pods" + part[4], namespace: part[1], name: part[3]}, true
}

// kubeAction is one verb that the simulator serves on a resource. The discovery
// documents name these and no others.
type kubeAction struct {
	resource, verb string
	query          []string // the parameters that it reads or that change nothing here
	run            func(*kubeRequest) (any, error)
}

func kubeActions() []kubeAction {
	list := []string{"labelSelector", "fieldSelector", "limit", "timeoutSeconds", "watch"}
	create := []string{"fieldManager", "fieldValidation"}
	remove := []string{"gracePeriodSeconds", "propagationPolicy"}
	return []kubeAction{
		{"namespaces", "create", create, (*kubeRequest).createNamespace},
		{"namespaces", "delete", remove, (*kubeRequest).deleteNamespace},
		{"namespaces", "get", nil, (*kubeRequest).getNamespace},
		{"namespaces", "list", list, (*kubeRequest).listNamespaces},
		{"pods", "create", create, (*kubeRequest).createPod},
		{"pods", "delete", remove, (*kubeRequest).deletePod},
		{"pods", "get", nil, (*kubeRequest).getPod},
		{"pods", "list", list, (*kubeRequest).listPods},
		{"pods/log", "get", []string{"container", "follow", "previous", "tailLines", "limitBytes"}, (*kubeRequest).podLog},
		{"pods/status", "get", nil, (*kubeRequest).getPod},
	}
}

// kubeRequest is one request of a caller with an access entry. Everything that
// it reads and changes is in one transaction.
type kubeRequest struct {
	kubeTarget
	q       *request
	tx      *sql.Tx
	cluster row
	user    string
	query   url.Values
	body    []byte
	stopped []string // the Pods whose programs the request ends
	created *kubePod // a Pod to place on a Fargate profile
}

// ServeKubernetes answers a request to the Kubernetes API of a cluster.
func (e *Engine) ServeKubernetes(w http.ResponseWriter, r *http.Request) {
	answer, err := e.kubernetes(w, r)
	if err != nil {
		kubeFail(w, err)
		return
	}
	if text, ok := answer.(kubeText); ok {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(text)
		return
	}
	code := http.StatusOK
	if r.Method == http.MethodPost {
		code = http.StatusCreated
	}
	kubeWrite(w, code, answer)
}

func (e *Engine) kubernetes(w http.ResponseWriter, r *http.Request) (any, error) {
	caller, ok := r.Context().Value(kubeCallerKey{}).(KubernetesCaller)
	if !ok || e == nil || len(e.bySigning["eks"]) == 0 {
		return nil, errKubeUnknown
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, kubeBodyBytes))
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		return nil, kubeRefuse(http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "The simulator takes a request body of at most %d bytes.", kubeBodyBytes)
	}
	if err != nil {
		return nil, kubeBad("The request body could not be read.")
	}
	k := &kubeRequest{q: &request{e: e, region: caller.Region, ctx: r.Context()}, query: r.URL.Query(), body: body}
	if k.tx, err = e.store.db.BeginTx(r.Context(), nil); err != nil {
		return nil, err
	}
	defer k.tx.Rollback()
	entry, err := k.enter(caller)
	if err != nil {
		return nil, err
	}
	for name := range r.Header {
		if strings.HasPrefix(name, "Impersonate-") {
			return nil, kubeRefuse(http.StatusForbidden, "Forbidden", "The simulator does not support impersonation.")
		}
	}
	_, _, path, _ := KubernetesCluster(r.URL.Path)
	answer, err := k.answer(r, entry, path)
	if err != nil {
		return nil, err
	}
	if err := k.tx.Commit(); err != nil {
		return nil, err
	}
	e.kubeStop(k.stopped)
	if k.created != nil {
		if err := e.placeEKSPod(r.Context(), k.created); err != nil {
			log.Printf("Amazon EKS leaves the placement of a new Pod to its worker: %v", err)
		}
		wake(e.eksWake)
	}
	return answer, nil
}

// enter finds the cluster and the access entry of the caller. Only an ACTIVE
// cluster in an API authentication mode has access entries.
func (k *kubeRequest) enter(caller KubernetesCaller) (entry row, err error) {
	k.cluster, err = k.q.eksLive(k.tx, "cluster", "", caller.Cluster)
	if err == nil {
		if status, _ := eksPhase(k.cluster.Document, k.q.now()); status != "ACTIVE" {
			return entry, errKubeUnknown
		}
		entry, err = findBy(k.tx, "eks", caller.Region, "accessEntry", caller.Cluster, caller.Principal, "name")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return entry, errKubeUnknown
	}
	if err != nil {
		return entry, err
	}
	k.user = strings.NewReplacer("{{SessionName}}", strings.ReplaceAll(caller.Session, "@", "-"), "{{SessionNameRaw}}", caller.Session).Replace(dataText(entry.Document["username"]))
	return entry, k.systemNamespaces()
}

// kubeRules are what the access policies allow on the resources that the
// simulator serves, from "Review access policy permissions" as read on
// 2026-12-24. "Read access" there is get, list and watch. The others name no
// verb on these resources and allow nothing here.
var kubeRules = map[string][]struct{ resources, verbs string }{
	"AmazonEKSClusterAdminPolicy":         {{"*", "*"}},
	"AmazonEKSAdminPolicy":                kubeEdit,
	"AmazonEKSEditPolicy":                 kubeEdit,
	"AmazonEKSAdminViewPolicy":            {{"*", "get list watch"}},
	"AmazonEKSViewPolicy":                 {{"namespaces pods pods/log pods/status", "get list watch"}},
	"AWSBackupFullAccessPolicyForBackup":  {{"*", "get list"}},
	"AWSBackupFullAccessPolicyForRestore": {{"*", "create get list"}},
	"AmazonEKSACKPolicy":                  {{"namespaces", "get list watch"}},
	"AmazonEKSLoadBalancingClusterPolicy": {{"namespaces pods", "get list watch"}},
	"AmazonEKSNetworkingClusterPolicy":    {{"pods", "get list watch"}},
	"AmazonEKSArgoCDClusterPolicy":        {{"namespaces", "create delete get patch update"}},
}

var kubeEdit = []struct{ resources, verbs string }{
	{"pods", "create delete deletecollection get list patch update watch"},
	{"namespaces pods/log pods/status", "get list watch"},
}

// authorize asks the access policies of the entry. A policy with a namespace
// scope allows only what is inside one of its namespaces.
func (k *kubeRequest) authorize(entry row, verb string) error {
	rows, err := k.tx.Query("SELECT policy, scope FROM aws_eks_access_policies WHERE entry=?", entry.ARN)
	if err != nil {
		return err
	}
	defer rows.Close()
	names := func(list, name string) bool { return list == "*" || slices.Contains(strings.Fields(list), name) }
	for rows.Next() {
		var policy, text string
		if err := rows.Scan(&policy, &text); err != nil {
			return err
		}
		var scope struct {
			Type       string
			Namespaces []string
		}
		if err := json.Unmarshal([]byte(text), &scope); err != nil {
			return err
		}
		allowed := false
		for _, rule := range kubeRules[strings.TrimPrefix(policy, eksPolicyPrefix)] {
			allowed = allowed || names(rule.resources, k.resource) && names(rule.verbs, verb)
		}
		if allowed && (scope.Type == "cluster" || k.namespace != "" && slices.ContainsFunc(scope.Namespaces, func(pattern string) bool { return latticeGlob(pattern, k.namespace) })) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	what, where := k.resource, "at the cluster scope"
	if k.name != "" {
		resource, _, _ := strings.Cut(k.resource, "/")
		what = fmt.Sprintf("%s %q", resource, k.name)
	}
	if k.namespace != "" {
		where = fmt.Sprintf("in the namespace %q", k.namespace)
	}
	return kubeRefuse(http.StatusForbidden, "Forbidden", "%s is forbidden: User %q cannot %s resource %q in API group \"\" %s", what, k.user, verb, k.resource, where)
}

// verb is the Kubernetes verb of a request.
func (k *kubeRequest) verb(method string) string {
	switch {
	case method == http.MethodGet && k.name != "":
		return "get"
	case method == http.MethodGet:
		if watch, err := strconv.ParseBool(k.query.Get("watch")); err == nil && watch {
			return "watch"
		}
		return "list"
	case method == http.MethodPost:
		return "create"
	case method == http.MethodDelete && k.name != "":
		return "delete"
	case method == http.MethodDelete:
		return "deletecollection"
	case method == http.MethodPatch:
		return "patch"
	}
	return "update"
}

func (k *kubeRequest) answer(r *http.Request, entry row, path string) (any, error) {
	below, resources := strings.CutPrefix(path, "api/v1/")
	if !resources || below == "" {
		return k.discover(r.Method, strings.TrimSuffix(path, "/"))
	}
	var served bool
	if k.kubeTarget, served = kubeTargetOf(below); !served {
		return nil, errKubeNowhere
	}
	verb := k.verb(r.Method)
	if err := k.authorize(entry, verb); err != nil {
		return nil, err
	}
	actions := kubeActions()
	i := slices.IndexFunc(actions, func(a kubeAction) bool { return a.resource == k.resource && a.verb == verb })
	if i < 0 || verb == "create" && (k.name != "" || k.resource == "pods" && k.namespace == "") {
		return nil, kubeRefuse(http.StatusMethodNotAllowed, "MethodNotAllowed", "The simulator does not support %s on %s.", verb, k.resource)
	}
	for name, values := range k.query {
		if name != "pretty" && name != "timeout" && !slices.Contains(actions[i].query, name) || len(values) != 1 {
			return nil, kubeBad("The simulator does not support the query parameter %q of this request.", name)
		}
	}
	if len(k.body) != 0 {
		if err := kubeJSON(r, k.body); err != nil {
			return nil, err
		}
	}
	return actions[i].run(k)
}

var errKubeNowhere = kubeRefuse(http.StatusNotFound, "NotFound", "the server could not find the requested resource")

// discover answers the documents that a client reads to learn what there is.
func (k *kubeRequest) discover(method, path string) (any, error) {
	if method != http.MethodGet {
		return nil, errKubeNowhere
	}
	switch path {
	case "version":
		version := dataText(k.cluster.Document["version"])
		major, minor, _ := strings.Cut(version, ".")
		return map[string]any{"major": major, "minor": minor, "gitVersion": "v" + version + ".0-tenkacloud-simulator", "gitCommit": "",
			"gitTreeState": "", "buildDate": "", "goVersion": "", "compiler": "", "platform": ""}, nil
	case "api":
		return map[string]any{"kind": "APIVersions", "versions": []string{"v1"}, "serverAddressByClientCIDRs": []any{}}, nil
	case "apis":
		return map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{}}, nil
	case "api/v1":
		var resources []map[string]any
		for _, a := range kubeActions() {
			if last := len(resources) - 1; last >= 0 && resources[last]["name"] == a.resource {
				resources[last]["verbs"] = append(resources[last]["verbs"].([]string), a.verb)
				continue
			}
			resource := map[string]any{"name": a.resource, "singularName": "pod", "namespaced": true, "kind": "Pod", "verbs": []string{a.verb}}
			if a.resource == "namespaces" {
				resource["singularName"], resource["namespaced"], resource["kind"] = "namespace", false, "Namespace"
			}
			resources = append(resources, resource)
		}
		return map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "v1", "resources": resources}, nil
	}
	return nil, errKubeNowhere
}

// kubeJSON checks that a body is one JSON object, so that every later reading of
// it sees the same members.
func kubeJSON(r *http.Request, body []byte) error {
	if given := r.Header.Get("Content-Type"); given != "" {
		if media, _, err := mime.ParseMediaType(given); err != nil || media != "application/json" {
			return kubeRefuse(http.StatusUnsupportedMediaType, "UnsupportedMediaType", "The simulator reads a request body only as application/json.")
		}
	}
	if !uniqueGroupJSON(body) {
		return kubeBad("The request body must be one JSON object without duplicate members.")
	}
	return nil
}

// decode reads the object of a create request twice: into its supported members
// and as it is, to find the others.
func (k *kubeRequest) decode(kind string, into any) (map[string]any, error) {
	var given map[string]any
	if err := json.Unmarshal(k.body, &given); err != nil || given == nil {
		return nil, kubeBad("The request body must be a JSON object of the kind %s.", kind)
	}
	if err := json.Unmarshal(k.body, into); err != nil {
		return nil, kubeBad("%s in version \"v1\" cannot be handled as a %s: %v", kind, kind, err)
	}
	if version, ok := given["apiVersion"]; ok && version != "v1" || given["kind"] != nil && given["kind"] != kind {
		return nil, kubeBad("The request creates an object of the apiVersion v1 and the kind %s.", kind)
	}
	return given, nil
}

// deleteOptions refuses an option of a delete request that would change what it
// does. The simulator deletes at once.
func (k *kubeRequest) deleteOptions() error {
	var given map[string]any
	if len(k.body) != 0 && json.Unmarshal(k.body, &given) != nil {
		return kubeBad("The request body must be DeleteOptions.")
	}
	if option := ecsUnread(given, "kind", "apiVersion", "gracePeriodSeconds", "propagationPolicy"); option != "" {
		return kubeBad("The simulator does not support %s of DeleteOptions.", option)
	}
	return nil
}

// kubeMeta is the metadata of an object.
type kubeMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid"`
	ResourceVersion   string            `json:"resourceVersion"`
	CreationTimestamp string            `json:"creationTimestamp"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
}

var (
	kubeLabelName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	kubeSubdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	kubeLabelPart = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
)

func kubePodName(name string) bool { return len(name) <= 253 && kubeSubdomain.MatchString(name) }

// kubeProblems collects what is wrong with a new object.
type kubeProblems []kubeCause

func (p *kubeProblems) add(field, format string, args ...any) {
	*p = append(*p, kubeCause{"FieldValueInvalid", fmt.Sprintf(format, args...), field})
}

// unread refuses the members that the simulator does not read. A member with
// its documented default changes nothing. One that differs from a member that is
// read only in case is refused even when it is empty: encoding/json takes it for
// that member.
func (p *kubeProblems) unread(field string, given any, defaults map[string]any, read ...string) {
	members := map[string]any{}
	all, _ := given.(map[string]any)
	for name, value := range all {
		if slices.ContainsFunc(read, func(known string) bool { return name != known && strings.EqualFold(name, known) }) {
			value = true
		}
		if standard, known := defaults[name]; !known || value != standard {
			members[name] = value
		}
	}
	if name := ecsUnread(members, read...); name != "" {
		p.add(strings.TrimPrefix(field+"."+name, "."), "The simulator does not support this member.")
	}
}

func (p kubeProblems) refusal(kind, name string) error {
	if len(p) == 0 {
		return nil
	}
	text := make([]string, len(p))
	for i, cause := range p {
		text[i] = cause.Field + ": " + cause.Message
	}
	return &kubeFailure{http.StatusUnprocessableEntity, "Invalid", fmt.Sprintf("%s %q is invalid: %s", kind, name, strings.Join(text, ", ")), p}
}

// checkMeta validates the metadata of a new object.
func (p *kubeProblems) checkMeta(m kubeMeta, given map[string]any) {
	p.unread("metadata", given["metadata"], nil, "name", "namespace", "labels", "annotations")
	if len(m.Labels) > kubeLabels {
		p.add("metadata.labels", "The simulator allows at most %d labels.", kubeLabels)
	}
	label := func(field, key string) {
		prefix, name, prefixed := strings.Cut(key, "/")
		if !prefixed {
			name = key
		}
		if !kubeLabelPart.MatchString(name) || prefixed && (len(prefix) > 253 || !kubeSubdomain.MatchString(prefix)) {
			p.add(field, "%q is not a Kubernetes label key.", key)
		}
	}
	for key, value := range m.Labels {
		label("metadata.labels", key)
		if value != "" && !kubeLabelPart.MatchString(value) {
			p.add("metadata.labels", "%q is not a Kubernetes label value.", value)
		}
	}
	for key := range m.Annotations {
		label("metadata.annotations", key)
	}
}

// create completes the metadata of a new object.
func (k *kubeRequest) create(m *kubeMeta) (seq int64, err error) {
	m.UID = newID("uuid", "")
	if seq, err = nextSeq(k.tx); err != nil {
		return 0, err
	}
	m.ResourceVersion, m.CreationTimestamp = strconv.FormatInt(seq, 10), kubeTime(k.q.now())
	return seq, nil
}

func kubeTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// kubeList answers the objects that the selectors of the request choose. field
// returns the fields that a fieldSelector can name.
func kubeList[T any](k *kubeRequest, kind string, all []T, meta func(T) kubeMeta, phase func(T) string) (any, error) {
	labels, err := kubeSelector(k.query.Get("labelSelector"))
	if err != nil {
		return nil, err
	}
	fields, err := kubeSelector(k.query.Get("fieldSelector"))
	if err != nil {
		return nil, err
	}
	for _, term := range fields {
		if !slices.Contains([]string{"metadata.name", "metadata.namespace", "status.phase"}, term.key) || term.operator == "" {
			return nil, kubeBad("The simulator does not support the field selector %q.", k.query.Get("fieldSelector"))
		}
	}
	items := []T{}
	for _, object := range all {
		m := meta(object)
		if labels.match(m.Labels) && fields.match(map[string]string{"metadata.name": m.Name, "metadata.namespace": m.Namespace, "status.phase": phase(object)}) {
			items = append(items, object)
		}
	}
	var next int64
	if err := k.tx.QueryRow("SELECT next FROM aws_catalog_sequence WHERE id=1").Scan(&next); err != nil {
		return nil, err
	}
	return map[string]any{"kind": kind + "List", "apiVersion": "v1", "metadata": map[string]any{"resourceVersion": strconv.FormatInt(next-1, 10)}, "items": items}, nil
}

// kubeTerm is one requirement of a selector: a key with a value (= or !=), or a
// key alone, which must exist.
type kubeTerm struct{ key, operator, value string }

type kubeTerms []kubeTerm

func kubeSelector(text string) (kubeTerms, error) {
	var terms kubeTerms
	if text == "" {
		return nil, nil
	}
	parts := strings.Split(text, ",")
	if len(parts) > kubeTermsMax {
		return nil, kubeBad("The simulator allows at most %d requirements in a selector.", kubeTermsMax)
	}
	for _, part := range parts {
		var term kubeTerm
		if key, value, ok := strings.Cut(part, "!="); ok {
			term = kubeTerm{key, "!=", value}
		} else if key, value, ok := strings.Cut(part, "="); ok {
			term = kubeTerm{key, "=", strings.TrimPrefix(value, "=")}
		} else {
			term = kubeTerm{key: part}
		}
		term.key, term.value = strings.TrimSpace(term.key), strings.TrimSpace(term.value)
		if term.key == "" || strings.ContainsAny(term.key+term.value, " !()<>=") {
			return nil, kubeBad("The simulator does not support the selector %q. It takes key=value, key!=value and key.", text)
		}
		terms = append(terms, term)
	}
	return terms, nil
}

func (s kubeTerms) match(values map[string]string) bool {
	for _, term := range s {
		value, given := values[term.key]
		if term.operator == "" && !given || term.operator == "=" && (!given || value != term.value) || term.operator == "!=" && given && value == term.value {
			return false
		}
	}
	return true
}

// kubeNamespace is a namespace as it is stored and answered.
type kubeNamespace struct {
	Kind       string            `json:"kind"`
	APIVersion string            `json:"apiVersion"`
	Metadata   kubeMeta          `json:"metadata"`
	Status     map[string]string `json:"status"`
}

func (k *kubeRequest) addNamespace(n *kubeNamespace) error {
	if _, err := k.create(&n.Metadata); err != nil {
		return err
	}
	if n.Metadata.Labels == nil {
		n.Metadata.Labels = map[string]string{}
	}
	n.Metadata.Labels["kubernetes.io/metadata.name"] = n.Metadata.Name
	n.Kind, n.APIVersion, n.Status = "Namespace", "v1", map[string]string{"phase": "Active"}
	document, err := kubeDocument(n)
	if err != nil {
		return err
	}
	return exactlyOne(k.tx.Exec("INSERT INTO aws_eks_namespaces(cluster,name,document) VALUES(?,?,?)", k.cluster.ARN, n.Metadata.Name, document))
}

// kubeDocument is an object as it is stored. It has no HTML escapes, which would
// make it several times as large as the request.
func kubeDocument(object any) (string, error) {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(object)
	return out.String(), err
}

// systemNamespaces adds the namespaces that a cluster has from its start with
// its first request, which may be a cluster of an earlier release.
func (k *kubeRequest) systemNamespaces() error {
	var n int
	if err := k.tx.QueryRow("SELECT count(*) FROM aws_eks_namespaces WHERE cluster=?", k.cluster.ARN).Scan(&n); err != nil || n != 0 {
		return err
	}
	for _, name := range kubeSystemNamespaces {
		if err := k.addNamespace(&kubeNamespace{Metadata: kubeMeta{Name: name}}); err != nil {
			return err
		}
	}
	return nil
}

func (k *kubeRequest) namespaces(where string, args ...any) ([]kubeNamespace, error) {
	rows, err := k.tx.Query("SELECT document FROM aws_eks_namespaces WHERE cluster=?"+where+" ORDER BY name", append([]any{k.cluster.ARN}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []kubeNamespace
	for rows.Next() {
		var n kubeNamespace
		var document []byte
		if err := rows.Scan(&document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(document, &n); err != nil {
			return nil, err
		}
		all = append(all, n)
	}
	return all, rows.Err()
}

func (k *kubeRequest) listNamespaces() (any, error) {
	all, err := k.namespaces("")
	if err != nil {
		return nil, err
	}
	return kubeList(k, "Namespace", all, func(n kubeNamespace) kubeMeta { return n.Metadata }, func(n kubeNamespace) string { return n.Status["phase"] })
}

func (k *kubeRequest) getNamespace() (any, error) {
	found, err := k.namespaces(" AND name=?", k.namespace)
	if err == nil && len(found) == 0 {
		return nil, kubeMissing("namespaces", k.namespace)
	}
	if err != nil {
		return nil, err
	}
	return found[0], nil
}

func (k *kubeRequest) createNamespace() (any, error) {
	var n kubeNamespace
	given, err := k.decode("Namespace", &struct{ Metadata *kubeMeta }{&n.Metadata})
	if err != nil {
		return nil, err
	}
	name := n.Metadata.Name
	var problems kubeProblems
	problems.unread("", given, nil, "kind", "apiVersion", "metadata")
	problems.checkMeta(n.Metadata, given)
	if !kubeLabelName.MatchString(name) || n.Metadata.Namespace != "" {
		problems.add("metadata.name", "A namespace needs a name of lowercase letters, digits and hyphens, at most 63 characters, and is in no namespace.")
	}
	if err := problems.refusal("Namespace", name); err != nil {
		return nil, err
	}
	all, err := k.namespaces("")
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(all, func(n kubeNamespace) bool { return n.Metadata.Name == name }) {
		return nil, kubeRefuse(http.StatusConflict, "AlreadyExists", "namespaces %q already exists", name)
	}
	var total int // of all clusters, each of which has the system namespaces
	if err := k.tx.QueryRow("SELECT count(*)-count(DISTINCT cluster)*? FROM aws_eks_namespaces", len(kubeSystemNamespaces)).Scan(&total); err != nil {
		return nil, err
	}
	if len(all) >= kubeNamespaces || total >= kubeAllNamespaces {
		return nil, kubeRefuse(http.StatusForbidden, "Forbidden", "namespaces %q is forbidden: the simulator keeps at most %d namespaces for a cluster and %d for all clusters.", name, kubeNamespaces, kubeAllNamespaces)
	}
	return &n, k.addNamespace(&n)
}

func (k *kubeRequest) deleteNamespace() (any, error) {
	if err := k.deleteOptions(); err != nil {
		return nil, err
	}
	found, err := k.getNamespace()
	if err != nil {
		return nil, err
	}
	if slices.Contains(kubeSystemNamespaces, k.namespace) {
		return nil, kubeRefuse(http.StatusForbidden, "Forbidden", "namespaces %q is forbidden: this namespace may not be deleted", k.namespace)
	}
	pods, err := kubePods(k.tx, "cluster=? AND namespace=?", k.cluster.ARN, k.namespace)
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		k.stopped = append(k.stopped, pod.Metadata.UID)
	}
	if err := exactlyOne(k.tx.Exec("DELETE FROM aws_eks_namespaces WHERE cluster=? AND name=?", k.cluster.ARN, k.namespace)); err != nil {
		return nil, err
	}
	return map[string]any{"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{}, "status": "Success",
		"details": map[string]any{"name": k.namespace, "kind": "namespaces", "uid": found.(kubeNamespace).Metadata.UID}}, nil
}
