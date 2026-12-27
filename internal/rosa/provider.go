// Package rosa serves a bounded subset of the Red Hat OpenShift Cluster
// Manager API. Only desired configuration is stored. No installer is run.
package rosa

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const (
	Name        = "rosa"
	Path        = "/api/clusters_mgmt/v1/clusters"
	Endpoint    = provider.Prefix + Name + Path
	maxBody     = 16 << 10
	limit       = 25
	account     = "000000000000"
	rolePrefix  = "arn:aws:iam::" + account + ":role/"
	namePattern = "^[a-z]([a-z0-9-]{0,13}[a-z0-9])?$"
	rolePattern = "^" + rolePrefix + "[A-Za-z0-9_-]{1,64}$"
	idPattern   = "^[a-f0-9]{32}$"
)

var (
	ownerName   = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
	clusterName = regexp.MustCompile(namePattern)
	roleARN     = regexp.MustCompile(rolePattern)
	clusterID   = regexp.MustCompile(idPattern)
	fieldName   = regexp.MustCompile("^[a-z_]+$")
	regions     = []string{"us-east-1", "us-west-2"}
)

func ValidOwner(name string) bool { return ownerName.MatchString(name) }

type Provider struct {
	db    *sql.DB
	owner string
}

// Allowed is also used for console discovery. Only the host sets the actor.
func (p *Provider) Allowed(ctx context.Context) bool {
	a, ok := provider.ActorFromContext(ctx)
	return ok && a.ExerciseIdentity == p.owner
}

type refusal struct {
	status int
	reason string
}

func (e refusal) Error() string   { return e.reason }
func invalid(reason string) error { return refusal{400, reason} }

type operation struct {
	method, path, name string
	status             int
}

var operations = []operation{
	{"GET", Path, "ListClusters", 200},
	{"POST", Path, "AddCluster", 201},
	{"GET", Path + "/{id}", "GetCluster", 200},
	{"PATCH", Path + "/{id}", "UpdateCluster", 200},
	{"DELETE", Path + "/{id}", "DeleteCluster", 204},
}

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	status, answer, err := p.serve(w, r)
	if err != nil {
		var f refusal
		if !errors.As(err, &f) {
			f = refusal{500, "The local cluster configuration operation failed."}
		}
		status = f.status
		answer = map[string]any{"kind": "Error", "status": status, "code": "SIM-ROSA-" + strconv.Itoa(status), "reason": f.reason}
	}
	w.WriteHeader(status)
	if status != http.StatusNoContent {
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func (p *Provider) serve(w http.ResponseWriter, r *http.Request) (int, any, error) {
	if !p.Allowed(r.Context()) {
		return 0, nil, refusal{403, "Only the configured ROSA owner can manage cluster settings."}
	}
	path := r.URL.EscapedPath()
	id := ""
	if after, found := strings.CutPrefix(path, Path+"/"); found && !strings.Contains(after, "/") {
		if !clusterID.MatchString(after) {
			return 0, nil, invalid("Use a 32-character lowercase hexadecimal cluster ID.")
		}
		id = after
		path = Path + "/{id}"
	} else if path != Path {
		return 0, nil, refusal{501, "This OpenShift Cluster Manager operation is not implemented."}
	}
	for _, op := range operations {
		if op.path != path || op.method != r.Method {
			continue
		}
		args, err := parseQuery(r.URL.RawQuery, op)
		if err != nil {
			return 0, nil, err
		}
		var in clusterInput
		if err = readBody(w, r, &in); err != nil {
			return 0, nil, err
		}
		result, err := p.run(r.Context(), op, id, args, in)
		if args.preview {
			return 204, nil, err
		}
		return op.status, result, err
	}
	return 0, nil, refusal{501, "This OpenShift Cluster Manager operation is not implemented."}
}

type query struct {
	page, size int
	preview    bool
}

func parseQuery(raw string, op operation) (query, error) {
	q := query{page: 1, size: 100}
	if len(raw) > 1024 {
		return q, invalid("Query exceeds 1024 bytes.")
	}
	params, err := url.ParseQuery(raw)
	if err != nil {
		return q, invalid("Malformed query.")
	}
	for k, vs := range params {
		if len(vs) != 1 {
			return q, invalid("Repeated query parameter.")
		}
		v := vs[0]
		switch {
		case op.name == "ListClusters" && (k == "page" || k == "size"):
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1000000 || k == "size" && n > 100 || strconv.Itoa(n) != v {
				return q, invalid("Use page 1 to 1000000 and size 1 to 100.")
			}
			if k == "page" {
				q.page = n
			} else {
				q.size = n
			}
		case (op.method == "POST" || op.method == "DELETE") && (k == "dryRun" || k == "dry_run"):
			if len(params) != 1 || v != "false" && v != "true" {
				return q, invalid("Supply one boolean dry-run parameter.")
			}
			q.preview = v == "true"
		default:
			return q, invalid("Unsupported query parameter.")
		}
	}
	return q, nil
}

type link struct {
	Kind *string `json:"kind"`
	ID   string  `json:"id"`
}
type awsSettings struct {
	Account string `json:"account_id"`
	STS     struct {
		Role string `json:"role_arn"`
	} `json:"sts"`
}
type nodes struct {
	Compute int `json:"compute"`
}
type clusterInput struct {
	Kind    *string     `json:"kind"`
	Name    string      `json:"name"`
	Region  link        `json:"region"`
	Product link        `json:"product"`
	AWS     awsSettings `json:"aws"`
	Multi   bool        `json:"multi_az"`
	Nodes   *nodes      `json:"nodes"`
}

func validWorkers(multi bool, count int) bool {
	return count >= 2 && count <= 12 && (!multi || count%3 == 0)
}

func (in *clusterInput) validate() error {
	if !clusterName.MatchString(in.Name) || in.Product.ID != "rosa" || in.Product.Kind != nil && *in.Product.Kind != "Product" {
		return invalid("Use product rosa and a 1–15 character cluster name starting with a lowercase letter and ending with a letter or digit.")
	}
	if (in.Region.ID != regions[0] && in.Region.ID != regions[1]) || in.Region.Kind != nil && *in.Region.Kind != "CloudRegion" {
		return invalid("Use us-east-1 or us-west-2.")
	}
	if in.AWS.Account != account || !roleARN.MatchString(in.AWS.STS.Role) {
		return invalid("Supply a simulated installer role and account 000000000000.")
	}
	if in.Nodes == nil {
		in.Nodes = &nodes{Compute: 2}
		if in.Multi {
			in.Nodes.Compute = 3
		}
	}
	if !validWorkers(in.Multi, in.Nodes.Compute) {
		return workerError()
	}
	return nil
}

func workerError() error {
	return invalid("Request 2–12 workers, in multiples of three for a multi-AZ cluster.")
}

func readBody(w http.ResponseWriter, r *http.Request, in *clusterInput) error {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			return refusal{413, "Request body exceeds 16 KiB."}
		}
		return invalid("Could not read the request.")
	}
	if r.Method != "POST" && r.Method != "PATCH" {
		if len(data) != 0 {
			return invalid("This operation takes no request body.")
		}
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !utf8.Valid(data) || !exactObject(json.NewDecoder(bytes.NewReader(data)), 0) {
		return invalid("Use one JSON object without nulls, arrays or repeated fields.")
	}
	if r.Method == "PATCH" {
		var patch struct {
			Kind  *string `json:"kind"`
			Nodes *nodes  `json:"nodes"`
		}
		err = d.Decode(&patch)
		in.Kind, in.Nodes = patch.Kind, patch.Nodes
		if in.Nodes == nil {
			return invalid("Supply nodes.compute.")
		}
	} else {
		err = d.Decode(in)
	}
	if err != nil || d.Decode(new(any)) != io.EOF || in.Kind != nil && *in.Kind != "Cluster" {
		return invalid("Invalid or unsupported cluster settings.")
	}
	if r.Method == "POST" {
		return in.validate()
	}
	return nil
}

// The standard struct decoder also accepts case variants, duplicate fields
// and nulls. None is a valid alternative spelling for an OCM configuration.
func exactObject(d *json.Decoder, depth int) bool {
	token, err := d.Token()
	if err != nil || token == nil || depth > 3 {
		return false
	}
	if token != json.Delim('{') {
		_, delim := token.(json.Delim)
		return depth > 0 && !delim
	}
	seen := map[string]bool{}
	for d.More() {
		name, err := d.Token()
		key, ok := name.(string)
		if err != nil || !ok || !fieldName.MatchString(key) || seen[key] || !exactObject(d, depth+1) {
			return false
		}
		seen[key] = true
	}
	end, err := d.Token()
	return err == nil && end == json.Delim('}')
}
