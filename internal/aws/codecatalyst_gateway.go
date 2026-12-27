package aws

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codecatalyst"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

type ccRoute struct {
	op, method, pattern string
	fields              []string
}

var ccRoutes = []ccRoute{
	{"ListSpaces", "POST", "/v1/spaces", []string{"nextToken"}},
	{"GetSpace", "GET", "/v1/spaces/*", nil},
	{"UpdateSpace", "PATCH", "/v1/spaces/*", []string{"description"}},
	{"DeleteSpace", "DELETE", "/v1/spaces/*", nil},
	{"ListProjects", "POST", "/v1/spaces/*/projects", []string{"nextToken", "maxResults"}},
	{"CreateProject", "PUT", "/v1/spaces/*/projects", []string{"displayName", "description"}},
	{"GetProject", "GET", "/v1/spaces/*/projects/*", nil},
	{"UpdateProject", "PATCH", "/v1/spaces/*/projects/*", []string{"description"}},
	{"DeleteProject", "DELETE", "/v1/spaces/*/projects/*", nil},
	{"ListWorkflows", "POST", "/v1/spaces/*/projects/*/workflows", []string{}},
	{"GetWorkflow", "GET", "/v1/spaces/*/projects/*/workflows/*", nil},
}

func CodeCatalystOperations() []string {
	names := make([]string, len(ccRoutes))
	for i, r := range ccRoutes {
		names[i] = r.op
	}
	return names
}

func isCodeCatalyst(r *http.Request) bool {
	return slices.Contains(r.Header.Values("X-Simulator-Service"), codecatalyst.Service) ||
		r53SigningService(r.Header.Get("Authorization")) == codecatalyst.Service ||
		(strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && (r.URL.Path == "/v1/spaces" || strings.HasPrefix(r.URL.Path, "/v1/spaces/")))
}

func ccError(w http.ResponseWriter, err error) {
	var fault codecatalyst.Fault
	if !errors.As(err, &fault) {
		fault = codecatalyst.Fault{Status: 500, Code: "InternalServerException", Message: "CodeCatalyst state operation failed."}
	}
	w.Header().Set("X-Amzn-Errortype", fault.Code)
	w.WriteHeader(fault.Status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": fault.Message})
}

// CodeCatalyst's public API uses bearer tokens. No bearer or IAM credentials
// are accepted here. Both identities must be the authenticated local operator.
func (g *Gateway) serveCodeCatalyst(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	actor, trusted := provider.ActorFromContext(r.Context())
	_, temporary := SDKIdentityFromContext(r.Context())
	if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != "simulator-admin" ||
		actor.ExerciseIdentity != actor.CredentialIdentity || temporary || len(r.Header.Values("Authorization")) != 0 ||
		len(r.Header.Values("X-Amz-Security-Token")) != 0 || r.Header.Get("X-Simulator-Service") != codecatalyst.Service {
		ccError(w, codecatalyst.Fault{Status: 403, Code: "AccessDeniedException", Message: "Select the authenticated local operator without cloud credentials."})
		return
	}
	for _, key := range []string{"Content-Type", "X-Simulator-Service", "X-Simulator-Principal", "X-Simulator-Region"} {
		if len(r.Header.Values(key)) > 1 {
			ccError(w, codecatalyst.Invalid("Ambiguous request headers."))
			return
		}
	}
	if r.URL.Path != r.URL.EscapedPath() || r.URL.ForceQuery || len(r.Header.Values("X-Amz-Target")) > 0 || len(r.Header.Values("Content-Encoding")) > 0 {
		ccError(w, codecatalyst.Invalid("Use a plain CodeCatalyst REST path and body."))
		return
	}
	for _, route := range ccRoutes {
		if ok, _ := path.Match(route.pattern, r.URL.Path); !ok || r.Method != route.method {
			continue
		}
		in, err := route.input(r)
		if err != nil {
			ccError(w, err)
			return
		}
		if g.CodeCatalyst == nil {
			break
		}
		result, err := g.CodeCatalyst.Execute(r.Context(), route.op, in)
		if err != nil {
			ccError(w, err)
			return
		}
		if route.op == "CreateProject" {
			w.WriteHeader(http.StatusCreated)
		}
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	ccError(w, codecatalyst.Fault{Status: 501, Code: "UnsupportedOperationException", Message: "This CodeCatalyst operation is not supported."})
}

func (route ccRoute) input(r *http.Request) (codecatalyst.Input, error) {
	var in codecatalyst.Input
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) > 3 {
		in.Space = parts[3]
	}
	if len(parts) > 5 {
		in.Project = parts[5]
	}
	if len(parts) > 7 {
		in.ID = parts[7]
	}
	if r.URL.RawQuery != "" {
		if route.op != "ListWorkflows" || len(r.URL.RawQuery) > 1024 {
			return in, codecatalyst.Invalid("Unexpected query.")
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q) == 0 {
			return in, codecatalyst.Invalid("Unexpected query.")
		}
		for key, v := range q {
			if len(v) != 1 {
				return in, codecatalyst.Invalid("Duplicate workflow query parameter.")
			}
			switch key {
			case "nextToken":
				in.NextToken = &v[0]
			case "maxResults":
				n, err := strconv.Atoi(v[0])
				if err != nil || strconv.Itoa(n) != v[0] {
					return in, codecatalyst.Invalid("Invalid maxResults.")
				}
				in.MaxResults = &n
			default:
				return in, codecatalyst.Invalid("Unsupported workflow query parameter.")
			}
		}
	}
	const limit = 16 << 10
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || len(data) > limit {
		return in, codecatalyst.Invalid("Request must fit in 16 KiB.")
	}
	if route.fields == nil {
		if len(data) != 0 {
			return in, codecatalyst.Invalid("This operation takes no request body.")
		}
		return in, nil
	}
	// REST-JSON clients may omit a payload when all members are optional.
	if len(data) == 0 {
		return in, nil
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var fields map[string]json.RawMessage
	if err != nil || media != "application/json" || !ccObject(data) || json.Unmarshal(data, &fields) != nil || fields == nil {
		return in, codecatalyst.Invalid("Use one application/json object.")
	}
	for key := range fields {
		if !slices.Contains(route.fields, key) {
			return in, codecatalyst.Invalid("Unsupported request field.")
		}
	}
	if json.Unmarshal(data, &in) != nil {
		return in, codecatalyst.Invalid("Invalid field type.")
	}
	return in, nil
}

func ccObject(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if !kmsUnicode(data) || kmsJSONValue(dec, 0) != nil {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

func LoadCodeCatalystFixture(file string) (*codecatalyst.Fixture, error) {
	const limit = 1 << 20
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("CodeCatalyst fixture must be a regular file of at most 1 MiB")
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit || !ccObject(data) {
		return nil, errors.New("invalid CodeCatalyst fixture JSON")
	}
	var fixture codecatalyst.Fixture
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var raw any
	if dec.Decode(&fixture) != nil || json.Unmarshal(data, &raw) != nil || !ccFixtureKeys(raw) {
		return nil, errors.New("invalid CodeCatalyst fixture fields")
	}
	return &fixture, nil
}

// DisallowUnknownFields checks placement, but accepts case variants of a
// struct tag. Reject those too so they cannot overwrite an earlier member.
func ccFixtureKeys(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if !ccFixtureKeys(item) {
				return false
			}
		}
	case map[string]any:
		for key, item := range v {
			switch key {
			case "spaces", "projects", "workflows", "definition":
				if !ccFixtureKeys(item) {
					return false
				}
			case "name", "displayName", "regionName", "description", "id", "sourceRepositoryName", "sourceBranchName", "path", "status", "runMode":
			default:
				return false
			}
		}
	}
	return true
}
