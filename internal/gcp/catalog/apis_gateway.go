package catalog

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// API Gateway stores the configuration graph only. A completed operation
// acknowledges a local change. It does not create a managed service, assign a
// hostname, serve traffic or grant a service account access to a backend.
var apiGateway = &API{
	Key: "apigateway.v1", Title: "API Gateway", Issues: []int{317}, Scope: "location",
	TypeURL: "type.googleapis.com/google.cloud.apigateway.v1.",
	Collections: []*Collection{
		{ID: "apis", Schema: "ApigatewayApi", Message: "Api", IDParam: "apiId", IDPattern: gatewayID, Global: true,
			Permission: "apigateway.apis", Generate: netopsStamp(nil), Mutable: []string{"displayName", "labels"},
			Unsupported: []string{"managedService"}},
		{ID: "configs", Schema: "ApigatewayApiConfig", Message: "ApiConfig", IDParam: "apiConfigId", IDPattern: gatewayID, Parent: "apis", Global: true,
			Permission: "apigateway.apiconfigs", Generate: netopsStamp(nil), Mutable: []string{"displayName", "labels"},
			Needs: []string{"openapiDocuments"}, FullViewFields: []string{"openapiDocuments"},
			Unsupported: []string{"grpcServices", "managedServiceConfigs", "gatewayServiceAccount"}},
		{ID: "gateways", Schema: "ApigatewayGateway", Message: "Gateway", IDParam: "gatewayId", IDPattern: gatewayID, Regional: true,
			Permission: "apigateway.gateways", Generate: netopsStamp(nil), Mutable: []string{"displayName", "labels", "apiConfig"},
			References: map[string]Reference{"apiConfig": {Collection: "configs", Blocks: true}}, Fit: requireGatewayConfig},
	},
	Bindings: []Binding{
		{Method: "projects.locations.apis.create", Kind: Create, Collection: "apis"},
		{Method: "projects.locations.apis.get", Kind: Get, Collection: "apis"},
		{Method: "projects.locations.apis.list", Kind: List, Collection: "apis"},
		{Method: "projects.locations.apis.patch", Kind: Patch, Collection: "apis"},
		{Method: "projects.locations.apis.delete", Kind: Delete, Collection: "apis"},
		{Method: "projects.locations.apis.configs.create", Kind: Create, Collection: "configs", Check: checkGatewayDocument},
		{Method: "projects.locations.apis.configs.get", Kind: Get, Collection: "configs"},
		{Method: "projects.locations.apis.configs.list", Kind: List, Collection: "configs"},
		{Method: "projects.locations.apis.configs.patch", Kind: Patch, Collection: "configs"},
		{Method: "projects.locations.apis.configs.delete", Kind: Delete, Collection: "configs"},
		{Method: "projects.locations.gateways.create", Kind: Create, Collection: "gateways"},
		{Method: "projects.locations.gateways.get", Kind: Get, Collection: "gateways"},
		{Method: "projects.locations.gateways.list", Kind: List, Collection: "gateways"},
		{Method: "projects.locations.gateways.patch", Kind: Patch, Collection: "gateways"},
		{Method: "projects.locations.gateways.delete", Kind: Delete, Collection: "gateways"},
		{Method: "projects.locations.operations.get", Kind: OperationGet},
		{Method: "projects.locations.operations.list", Kind: OperationList},
	},
	Bounds: []string{
		"Global APIs and configs, regional gateway configuration only. A completed operation saves metadata. No hostname, deployment or traffic.",
		"One base64 JSON Swagger 2.0 document per config. Only get with view=FULL returns it. No gRPC, managed services or service accounts.",
	},
}

var gatewayID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// A mask may clear an absent field. An update must still leave the gateway
// attached to a config after the catalog has resolved the reference.
func requireGatewayConfig(q *request, _ *sql.Tx, _, document map[string]any) error {
	if ref, _ := document["apiConfig"].(string); !strings.HasPrefix(ref, "projects/"+q.e.cfg.Project+"/locations/global/apis/") {
		return invalid("A gateway requires an apiConfig from this project.")
	}
	return nil
}

// The document is inert. Check its envelope without loading referenced files
// or attempting to compile an API definition.
func checkGatewayDocument(body map[string]any) error {
	docs, _ := body["openapiDocuments"].([]any)
	if len(docs) != 1 {
		return invalid("Supply one OpenAPI document.")
	}
	entry, _ := docs[0].(map[string]any)
	file, _ := entry["document"].(map[string]any)
	path, _ := file["path"].(string)
	contents, _ := file["contents"].(string)
	if strings.TrimSpace(path) == "" || len(path) > 1024 || strings.ContainsAny(path, "\x00\r\n") {
		return invalid("Supply a document path of up to 1024 bytes.")
	}
	data, err := base64.StdEncoding.DecodeString(contents)
	if err != nil {
		data, err = base64.URLEncoding.DecodeString(contents)
	}
	var spec struct {
		Swagger string `json:"swagger"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths map[string]json.RawMessage `json:"paths"`
	}
	if err != nil || !utf8.Valid(data) || json.Unmarshal(data, &spec) != nil || spec.Swagger != "2.0" ||
		strings.TrimSpace(spec.Info.Title) == "" || strings.TrimSpace(spec.Info.Version) == "" || spec.Paths == nil {
		return invalid("Supply a base64-encoded Swagger 2.0 JSON document with info.title, info.version and paths.")
	}
	return nil
}
