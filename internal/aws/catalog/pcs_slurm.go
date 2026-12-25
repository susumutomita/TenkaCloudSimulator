package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// The scheduler of an AWS PCS cluster whose slurmRest is STANDARD: a subset of
// the Slurm REST API on the ordinary authenticated listener. It is not Slurm.
// pcs_jobs.go has the jobs, which run in the contained interpreter.

const (
	// pcsSlurmPath and then {region}/{cluster ID} is the base URL of one cluster.
	pcsSlurmPath = "/_pcs/"
	// pcsSlurmRoot is the path of slurmrestd itself. One address can belong to
	// one cluster only, see pcsSlurmListener.
	pcsSlurmRoot = "/slurm/"
	// No IAM action exists for the Slurm REST API. This is the action of AWS PCS
	// whose answer has the endpoints and the shared secret of the scheduler.
	pcsSlurmAction = "pcs:RegisterComputeNodeGroupInstance"
)

// slurmFailure is an error of the Slurm REST API with the number and the text
// that Slurm gives it.
type slurmFailure struct {
	status, number    int
	text, description string
}

func (f *slurmFailure) Error() string { return f.description }

func slurmFail(status, number int, text, format string, args ...any) error {
	return &slurmFailure{status, number, text, fmt.Sprintf(format, args...)}
}

func slurmUnsupported(status int, format string, args ...any) error {
	return slurmFail(status, 2036, "Requested operation not supported on this system", format, args...)
}

// slurmUnknown refuses a path, with the first sentence that Slurm answers.
func slurmUnknown(format string, args ...any) error {
	return slurmFail(http.StatusNotFound, 9006, "Unable to find requested URL endpoint.", format, args...)
}

// slurmNoToken refuses the authentication of Slurm.
func slurmNoToken(header string) error {
	return slurmFail(http.StatusUnauthorized, 9008, "Authentication failure", "The simulator issues and accepts no JSON Web Token of Slurm. Send its access token in X-Simulator-Token and no %s header.", header)
}

// slurmNumber is a number that Slurm may leave unset or infinite.
func slurmNumber(set bool, n int64) map[string]any {
	return map[string]any{"set": set, "infinite": false, "number": n}
}

func pcsSlurmRest(cluster row) bool {
	return lookupPath(cluster.Document, "slurmConfiguration.slurmRest.mode") == "STANDARD"
}

// pcsSlurmListener is the cluster that answers at pcsSlurmRoot and reports the
// listener as its endpoint: the oldest one that serves the Slurm REST API.
func (e *Engine) pcsSlurmListener(db querier) (row, bool, error) {
	clusters, err := listKind(db, "pcs", "cluster")
	for _, cluster := range clusters {
		if cluster = pcsEffective(cluster, e.cfg.Now()); pcsSlurmRest(cluster) && pcsAdmits(cluster.Document, "ACTIVE") {
			return cluster, true, nil
		}
	}
	return row{}, false, err
}

// pcsEndpoints adds the endpoint of a cluster, when the Slurm REST API of that
// cluster answers at the address that accepted this request.
func (q *request) pcsEndpoints(cluster row, doc map[string]any) {
	origin, ok := loopbackOrigin(q.ctx, q.tls)
	address, plain := strings.CutPrefix(origin, "http://")
	if !ok || !plain || !pcsSlurmRest(cluster) {
		return
	}
	listener, found, err := q.e.pcsSlurmListener(q.readStore())
	if err != nil {
		q.useErr = err
		return
	}
	if !found || listener.ARN != cluster.ARN {
		return
	}
	host, port, _ := net.SplitHostPort(address)
	endpoint := map[string]any{"type": "SLURMRESTD", "privateIpAddress": host, "port": port}
	if strings.Contains(host, ":") {
		endpoint["privateIpAddress"], endpoint["ipv6Address"] = "", host
	}
	doc["endpoints"] = []any{endpoint}
}

func (e *Engine) pcsSlurmBinding(r *http.Request) *binding {
	own, root := strings.HasPrefix(r.URL.Path, pcsSlurmPath), strings.HasPrefix(r.URL.Path, pcsSlurmRoot)
	if r.Header.Get("X-Amz-Target") != "" || !own && !root {
		return nil
	}
	for _, b := range e.bindings {
		if b.spec.Model != "pcs" {
			continue
		}
		if own {
			return b
		}
		// An S3 bucket may have the name slurm.
		if restService(r) != "" {
			return nil
		}
		if _, found, err := e.pcsSlurmListener(e.store.db); found || err != nil {
			return b
		}
	}
	return nil
}

func (e *Engine) serveSlurm(w http.ResponseWriter, r *http.Request) bool {
	b := e.pcsSlurmBinding(r)
	if b == nil {
		return false
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	q := &request{e: e, b: b, principal: principal, ctx: r.Context(), tls: r.TLS != nil, header: r.Header, w: w}
	w.Header().Set("Cache-Control", "no-store")
	cluster, version, answer, err := q.slurm(r)
	status, failures := http.StatusOK, []any{}
	if err != nil {
		var refused *slurmFailure
		var f *fault
		switch {
		case errors.As(err, &refused):
		case errors.As(err, &f) && f.kind == "denied":
			refused = &slurmFailure{http.StatusForbidden, 2002, "Access/permission denied", f.message}
		case errors.As(err, &f):
			refused = &slurmFailure{http.StatusBadRequest, 9001, "Failure during parsing", f.message}
		default:
			refused = &slurmFailure{http.StatusInternalServerError, -1, "Unspecified error", "The simulator could not read or change its state."}
		}
		status, answer = refused.status, map[string]any{}
		// Slurm 25.11 answers what its controller refuses with 500, and 26.05 with 422.
		if status == http.StatusInternalServerError && refused.number >= 2000 && pcsSlurmVersion(cluster) != "25.11" {
			status = http.StatusUnprocessableEntity
		}
		failures = append(failures, map[string]any{"error_number": refused.number, "error": refused.text, "description": refused.description, "source": "TenkaCloud Simulator"})
	}
	if output, text := answer.(string); text {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, output)
		return true
	}
	body := answer.(map[string]any)
	if body["warnings"] == nil {
		body["warnings"] = []any{}
	}
	body["errors"] = failures
	plugin := map[string]any{"name": "TenkaCloud Simulator subset of the Slurm REST API"}
	if version != "" {
		plugin["data_parser"] = "data_parser/" + version
	}
	body["meta"] = map[string]any{
		"plugin":  plugin,
		"client":  map[string]any{"user": principal},
		"command": []any{}, "slurm": map[string]any{"cluster": cluster.Name},
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
	return true
}

// slurm answers one request with a JSON object or, for the output of a job,
// with text. The version is that of the API, when the cluster serves it.
func (q *request) slurm(r *http.Request) (cluster row, version string, answer any, err error) {
	region, id, path := "", "", r.URL.Path
	if own, ok := strings.CutPrefix(path, pcsSlurmPath); ok {
		parts := strings.SplitN(own, "/", 3)
		if len(parts) != 3 || !slices.Contains(q.e.cfg.Regions, parts[0]) || parts[1] == "" {
			return row{}, "", nil, slurmUnknown("The base URL of a cluster is %s{region}/{cluster ID}.", pcsSlurmPath)
		}
		region, id, path = parts[0], parts[1], "/"+parts[2]
	}
	for name := range q.header {
		if strings.HasPrefix(name, "X-Slurm-") {
			return row{}, "", nil, slurmNoToken("X-SLURM-USER")
		}
	}
	if authorization := q.header.Get("Authorization"); authorization != "" && credentialService(r) == "" {
		return row{}, "", nil, slurmNoToken("Authorization")
	}
	if id == "" {
		listener, found, err := q.e.pcsSlurmListener(q.e.store.db)
		if err != nil || !found {
			return row{}, "", nil, errors.Join(err, errors.New("the cluster of the Slurm REST API is gone"))
		}
		region, id = listener.Region, listener.ID
	}
	stated, err := q.e.region(r, q.b)
	if err != nil {
		return row{}, "", nil, err
	}
	if q.header.Get("Authorization")+q.header.Get("X-Simulator-Region") != "" && stated != region {
		return row{}, "", nil, invalid("The Region of the request and of the cluster disagree.")
	}
	q.region = region
	// Decided on the ARN alone, so a caller without the permission does not
	// learn whether the cluster exists.
	if err := q.authorizeAction(pcsSlurmAction, q.formatARN(q.b.spec.resource("cluster"), id, id, nil)); err != nil {
		return row{}, "", nil, err
	}
	cluster, err = findBy(q.e.store.db, "pcs", region, "cluster", "", id, "id")
	if err == nil {
		cluster = pcsEffective(cluster, q.now())
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && !(pcsSlurmRest(cluster) && pcsAdmits(cluster.Document, "ACTIVE")) {
		return row{}, "", nil, slurmUnknown("No ACTIVE cluster %s with the slurmRest mode STANDARD is in %s.", id, region)
	}
	if err != nil {
		return row{}, "", nil, err
	}
	for _, served := range pcsSlurmAPIs[pcsSlurmVersion(cluster)] {
		if strings.HasPrefix(path, pcsSlurmRoot+served+"/") {
			version = served
		}
	}
	answer, err = q.slurmOperation(r, cluster, version, path)
	return cluster, version, answer, err
}

func (q *request) slurmOperation(r *http.Request, cluster row, version, path string) (any, error) {
	if r.URL.RawQuery != "" {
		return nil, slurmFail(http.StatusUnprocessableEntity, 9000, "Query empty or not RFC7320 compliant", "The simulator supports no query parameter here.")
	}
	path = strings.TrimSuffix(path, "/")
	if id, ok := strings.CutPrefix(path, "/jobs/"); ok && r.Method == http.MethodGet {
		if id, ok = strings.CutSuffix(id, "/output"); ok {
			return q.slurmOutput(cluster, id)
		}
	}
	if strings.HasPrefix(path, "/slurmdb/") {
		return nil, slurmUnsupported(http.StatusNotImplemented, "The accounting operations need the accounting mode STANDARD, which the simulator does not have.")
	}
	if version == "" {
		return nil, slurmUnknown("The simulator serves the cluster, which has Slurm %s, below %s with the versions %s.", pcsSlurmVersion(cluster), pcsSlurmRoot, strings.Join(pcsSlurmAPIs[pcsSlurmVersion(cluster)], ", "))
	}
	path = strings.TrimPrefix(path, pcsSlurmRoot+version+"/")
	kind, name, named := strings.Cut(path, "/")
	switch operation := r.Method + " " + kind; {
	case operation == "GET ping" && !named:
		ping := map[string]any{"hostname": "TenkaCloud Simulator", "responding": true, "primary": true}
		if version != "v0.0.45" {
			ping["pinged"], ping["mode"] = "UP", "primary" // Removed from v0.0.45.
		}
		return map[string]any{"pings": []any{ping}}, nil
	case path == "job/submit" && r.Method == http.MethodPost:
		return q.slurmSubmit(r, cluster)
	case operation == "DELETE job" && named:
		return q.slurmCancel(cluster, name)
	case operation == "GET jobs" && !named, operation == "GET job" && named:
		return q.slurmJobs(cluster, name)
	case operation == "GET nodes" && !named, operation == "GET node" && named:
		return q.slurmNodes(cluster, name)
	case operation == "GET partitions" && !named, operation == "GET partition" && named:
		return q.slurmPartitions(cluster, name)
	case slices.Contains([]string{"diag", "job", "jobs", "licenses", "node", "nodes", "reconfigure", "reservation", "reservations", "shares"}, kind):
		return nil, slurmUnsupported(http.StatusNotImplemented, "The simulator does not implement %s %s%s/%s.", r.Method, pcsSlurmRoot, version, path)
	}
	return nil, slurmUnknown("The Slurm REST API has no such operation.")
}

// pcsNodes are the nodes 1 to Count of a compute node group. Slurm of AWS PCS
// names them after the group.
type pcsNodes struct {
	Group string
	Count int
}

// pcsNodeList is a list of nodes as Slurm writes it.
func pcsNodeList(nodes []pcsNodes) string {
	parts := make([]string, len(nodes))
	for i, n := range nodes {
		if parts[i] = fmt.Sprintf("%s-[1-%d]", n.Group, n.Count); n.Count == 1 {
			parts[i] = n.Group + "-1"
		}
	}
	return strings.Join(parts, ",")
}

func pcsNodeCount(nodes []pcsNodes) (count int) {
	for _, n := range nodes {
		count += n.Count
	}
	return count
}

// pcsPartitions reads the ACTIVE queues of a cluster, which are its partitions,
// and the nodes of each: those that its ACTIVE compute node groups scale to.
func (e *Engine) pcsPartitions(db querier, region, cluster string) (queues []row, nodes map[string][]pcsNodes, err error) {
	groups, err := list(db, "pcs", region, "computeNodeGroup", cluster)
	if err != nil {
		return nil, nil, err
	}
	stored, err := list(db, "pcs", region, "queue", cluster)
	if err != nil {
		return nil, nil, err
	}
	now, byID := e.cfg.Now(), map[string]pcsNodes{}
	for _, group := range groups {
		most, _ := Number(lookupPath(group.Document, "scalingConfiguration.maxInstanceCount"))
		if group = pcsEffective(group, now); most >= 1 && pcsAdmits(group.Document, "ACTIVE") {
			byID[group.ID] = pcsNodes{group.Name, int(most)}
		}
	}
	nodes = map[string][]pcsNodes{}
	for _, queue := range stored {
		if queue = pcsEffective(queue, now); !pcsAdmits(queue.Document, "ACTIVE") {
			continue
		}
		queues = append(queues, queue)
		for _, id := range refValues(queue.Document, "computeNodeGroupConfigurations[].computeNodeGroupId") {
			if group, ok := byID[id]; ok && !slices.Contains(nodes[queue.ID], group) {
				nodes[queue.ID] = append(nodes[queue.ID], group)
			}
		}
	}
	return queues, nodes, nil
}

func (q *request) slurmPartitions(cluster row, name string) (any, error) {
	queues, nodes, err := q.e.pcsPartitions(q.e.store.db, cluster.Region, cluster.ID)
	if err != nil {
		return nil, err
	}
	partitions := []any{}
	for _, queue := range queues {
		if name == "" || name == queue.Name {
			partitions = append(partitions, map[string]any{
				"name": queue.Name, "cluster": cluster.Name, "partition": map[string]any{"state": []any{"UP"}},
				"nodes": map[string]any{"configured": pcsNodeList(nodes[queue.ID]), "total": pcsNodeCount(nodes[queue.ID])},
			})
		}
	}
	if name != "" && len(partitions) == 0 {
		missing := "Unable to find partition " + name
		if pcsSlurmVersion(cluster) != "25.11" {
			return map[string]any{"warnings": []any{map[string]any{"description": missing, "source": "TenkaCloud Simulator"}}}, nil
		}
		return nil, slurmFail(http.StatusUnprocessableEntity, 9000, "Query empty or not RFC7320 compliant", "%s", missing)
	}
	return map[string]any{"partitions": partitions, "last_update": slurmNumber(true, q.now().Unix())}, nil
}

func (q *request) slurmNodes(cluster row, name string) (any, error) {
	queues, partitions, err := q.e.pcsPartitions(q.e.store.db, cluster.Region, cluster.ID)
	if err != nil {
		return nil, err
	}
	running, err := pcsJobs(q.e.store.db, "cluster=? AND state='RUNNING'", cluster.ARN)
	if err != nil {
		return nil, err
	}
	groups, names := []pcsNodes{}, map[string][]any{}
	for _, queue := range queues {
		for _, group := range partitions[queue.ID] {
			if names[group.Group] == nil {
				groups = append(groups, group)
			}
			names[group.Group] = append(names[group.Group], queue.Name)
		}
	}
	nodes := []any{}
	for _, group := range groups {
		busy := 0
		for _, job := range running {
			for _, held := range job.Nodes {
				if held.Group == group.Group {
					busy = held.Count
				}
			}
		}
		for i := 1; i <= group.Count; i++ {
			node := group.Group + "-" + strconv.Itoa(i)
			if name != "" && name != node {
				continue
			}
			// No instance exists, which Slurm calls powered down.
			state := []any{"IDLE", "CLOUD", "POWERED_DOWN"}
			if i <= busy {
				state = []any{"ALLOCATED", "CLOUD"}
			}
			nodes = append(nodes, map[string]any{"name": node, "state": state, "partitions": names[group.Group]})
		}
	}
	if name != "" && len(nodes) == 0 {
		return nil, slurmFail(http.StatusInternalServerError, 2018, "Invalid node name specified", "No queue of the cluster has a node %s.", name)
	}
	return map[string]any{"nodes": nodes, "last_update": slurmNumber(true, q.now().Unix())}, nil
}
