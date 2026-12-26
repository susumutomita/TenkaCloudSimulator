package vmwarecloud

import (
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// Field describes one member of a request body or one query parameter with the
// name of the official API. The checks, the console and the API reference are
// all made from it.
type Field struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"` // string, integer, boolean or object
	List     bool     `json:"list,omitempty"`
	Required bool     `json:"required,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	Fields   []Field  `json:"fields,omitempty"`
	// Unserved is a member of the official API that the simulator refuses when
	// it has a value.
	Unserved bool `json:"-"`
}

func text(name string, enum ...string) Field { return Field{Name: name, Type: "string", Enum: enum} }
func number(name string) Field               { return Field{Name: name, Type: "integer"} }
func flag(name string) Field                 { return Field{Name: name, Type: "boolean"} }
func (f Field) required() Field              { f.Required = true; return f }
func (f Field) list() Field                  { f.List = true; return f }
func unserved(kind string, names ...string) []Field {
	fields := []Field{}
	for _, name := range names {
		fields = append(fields, Field{Name: name, Type: kind, Unserved: true})
	}
	return fields
}

const (
	singleHost = "1NODE"
	singleAZ   = "SingleAZ"
	multiAZ    = "MultiAZ"
)

var hostTypes = []string{"i3.metal", "r5.metal", "i3en.metal", "i4i.metal", "c6i.metal", "m7i.metal-48xl", "m7i.metal-24xl"}

var licences = []string{"DISABLED", "CUSTOMER_SUPPLIED", "ENABLED", "disabled", "enabled"}

var licensing = Field{Name: "msft_license_config", Type: "object", Fields: []Field{
	text("mssql_licensing", licences...), text("windows_licensing", licences...), flag("academic_license")}}

var sddcFields = append([]Field{
	text("name").required(), text("provider", "AWS").required(), number("num_hosts").required(), text("region").required(),
	text("sddc_type", singleHost, "DEFAULT", singleAZ, multiAZ), text("deployment_type", singleAZ, multiAZ), text("host_instance_type", hostTypes...),
	{Name: "account_link_sddc_config", Type: "object", List: true, Fields: []Field{text("connected_account_id").required(), text("customer_subnet_ids").list().required()}},
	{Name: "account_link_config", Type: "object", Fields: []Field{flag("delay_account_link")}},
	text("vpc_cidr"), text("vxlan_subnet"), flag("skip_creating_vxlan"), text("sso_domain"),
	text("size", "medium", "large", "nsx_small", "nsx_large", "MEDIUM", "LARGE", "NSX_SMALL", "NSX_LARGE"), text("vsan_version", "vsan1", "vsanesa", "novsan"), licensing,
}, slices.Concat(unserved("string", "existing_vpc_id", "outpost_id", "billing_account_id", "sddc_id", "sddc_template_id"),
	unserved("integer", "storage_capacity"))...)

var clusterFields = append([]Field{number("num_hosts").required(), text("host_instance_type", hostTypes...), number("host_cpu_cores_count"), licensing},
	append(unserved("integer", "storage_capacity"), Field{Name: "availability_zones", Type: "string", List: true, Unserved: true})...)

var esxFields = append([]Field{number("num_hosts").required(), text("cluster_id"), text("esxs").list()},
	append(unserved("boolean", "strict_placement"), unserved("string", "availability_zone")...)...)

// operation is one operation of the official API. Name is that of the official
// Go client.
type operation struct {
	Name, Method, Path string
	Query, Body        []Field
	Status             int // 200 when it is not set
	handle             func(*call) (any, error)
}

const (
	orgPath  = "/vmc/api/orgs/{org}"
	sddcPath = orgPath + "/sddcs/{sddc}"
)

var filter = unserved("string", "$filter")

// operations are read in order; a path that differs in one literal comes first.
var operations = []operation{
	{Name: "Orgs.List", Method: http.MethodGet, Path: "/vmc/api/orgs", handle: listOrgs},
	{Name: "Orgs.Get", Method: http.MethodGet, Path: orgPath, handle: getOrg},

	{Name: "ConnectedAccounts.Get", Method: http.MethodGet, Path: orgPath + "/account-link/connected-accounts", Query: []Field{text("provider", "AWS", "ZEROCLOUD", "ZeroCloud")}, handle: listAccounts},
	{Name: "CompatibleSubnets.Get", Method: http.MethodGet, Path: orgPath + "/account-link/compatible-subnets", Query: []Field{text("linkedAccountId").required(), text("region"), text("sddc"),
		flag("forceRefresh"), text("instanceType", hostTypes...), text("sddcType", singleHost, singleAZ, multiAZ), number("numOfHosts")}, handle: listSubnets},
	{Name: "SddcConnections.Get", Method: http.MethodGet, Path: orgPath + "/account-link/sddc-connections", Query: []Field{text("sddc")}, handle: listConnections},

	{Name: "Sddcs.List", Method: http.MethodGet, Path: orgPath + "/sddcs", Query: append([]Field{flag("includeDeleted")}, filter...), handle: listSDDCs},
	{Name: "Sddcs.Create", Method: http.MethodPost, Path: orgPath + "/sddcs", Query: []Field{flag("validateOnly")}, Body: sddcFields, Status: http.StatusCreated, handle: createSDDC},
	{Name: "Sddcs.Get", Method: http.MethodGet, Path: sddcPath, handle: getSDDC},
	{Name: "Sddcs.Patch", Method: http.MethodPatch, Path: sddcPath, Body: []Field{text("name").required()}, handle: renameSDDC},
	{Name: "Sddcs.Delete", Method: http.MethodDelete, Path: sddcPath, Query: []Field{flag("retain_configuration"), text("template_name"), flag("force")}, handle: deleteSDDC},
	{Name: "Primarycluster.Get", Method: http.MethodGet, Path: sddcPath + "/primarycluster", handle: getPrimaryCluster},
	{Name: "Clusters.Create", Method: http.MethodPost, Path: sddcPath + "/clusters", Body: clusterFields, Status: http.StatusCreated, handle: addCluster},
	{Name: "Clusters.Delete", Method: http.MethodDelete, Path: sddcPath + "/clusters/{cluster}", handle: removeCluster},
	{Name: "Esxs.Create", Method: http.MethodPost, Path: sddcPath + "/esxs", Query: []Field{text("action")}, Body: esxFields, Status: http.StatusCreated, handle: changeHosts},

	{Name: "Tasks.List", Method: http.MethodGet, Path: orgPath + "/tasks", Query: filter, handle: listTasks},
	{Name: "Tasks.Get", Method: http.MethodGet, Path: orgPath + "/tasks/{task}", handle: getTask},
	{Name: "Tasks.Update", Method: http.MethodPost, Path: orgPath + "/tasks/{task}", Query: []Field{text("action", "cancel")}, handle: cancelTask},
}

// needsSDDC are the operations of the official client that talk to vCenter
// Server, NSX or a running host.
var needsSDDC = []string{
	"POST " + sddcPath + "/add-hosts-precheck", "POST " + sddcPath + "/convert", "GET " + sddcPath + "/sddc-template",
	"GET " + sddcPath + "/enablements", "POST " + sddcPath + "/enablements/{enablement}",
	"GET " + sddcPath + "/addons/{addonType}/credentials", "POST " + sddcPath + "/addons/{addonType}/credentials",
	"GET " + sddcPath + "/addons/{addonType}/credentials/{name}", "PUT " + sddcPath + "/addons/{addonType}/credentials/{name}",
	"POST " + sddcPath + "/clusters/{cluster}/reconfigure", "GET " + sddcPath + "/clusters/{cluster}/config/constraints",
	"POST " + sddcPath + "/clusters/{cluster}/msft-licensing/publish",
	"PUT " + sddcPath + "/dns/private", "PUT " + sddcPath + "/dns/public", "PUT " + sddcPath + "/management-vms/{managementVmId}/dns/{ipType}",
	"GET " + sddcPath + "/networking/connectivity-tests", "POST " + sddcPath + "/networking/connectivity-tests",
}

// notServed are the other operations of the official client. They need VMware's
// link template, billing, reservations or limits of a real organization.
var notServed = []string{
	"POST /vmc/api/locale", "GET /vmc/api/customer-support/inputs",
	"GET " + orgPath + "/account-link", "GET " + orgPath + "/account-link/compatible-subnets-async", "POST " + orgPath + "/account-link/compatible-subnets-async",
	"POST " + orgPath + "/account-link/compatible-subnets", "POST " + orgPath + "/account-link/map-customer-zones",
	"DELETE " + orgPath + "/account-link/connected-accounts/{linkedAccountPathId}",
	"GET " + orgPath + "/payment-methods", "GET " + orgPath + "/providers", "GET " + orgPath + "/tos",
	"GET " + orgPath + "/reservations", "GET " + orgPath + "/reservations/{reservation}/mw", "PUT " + orgPath + "/reservations/{reservation}/mw",
	"GET " + orgPath + "/sddc-templates", "GET " + orgPath + "/sddc-templates/{templateId}", "DELETE " + orgPath + "/sddc-templates/{templateId}",
	"GET " + orgPath + "/sddcs/provision-spec", "GET " + orgPath + "/storage/cluster-constraints",
	"GET " + orgPath + "/subscriptions", "POST " + orgPath + "/subscriptions", "GET " + orgPath + "/subscriptions/offer-instances",
	"GET " + orgPath + "/subscriptions/products", "GET " + orgPath + "/subscriptions/{subscription}",
	"GET " + orgPath + "/aws/resources/servicequotas/requests", "GET " + orgPath + "/aws/resources/servicequotas/requests/{serviceQuotaRequestId}",
	"POST " + orgPath + "/tbrs/reservation", "GET " + orgPath + "/tbrs/support-window", "PUT " + orgPath + "/tbrs/support-window/{id}",
}

// Bounds say what the provider does not do and where it stops.
var Bounds = []string{
	"Nothing here runs vSphere. An SDDC, its clusters and its hosts are configuration in the state FAILED, never READY, and have no address of a vCenter Server or NSX. The task that would provision them ends as FAILED with the reason. Tasks that only change or delete configuration end as FINISHED.",
	"Because no SDDC is ever READY, clusters and hosts can be added to and removed from a FAILED one. The real service allows that only for an SDDC that is READY.",
	"The connected AWS account is the one that this simulator serves, 000000000000. It is connected from the start and stays connected. Compatible subnets are the subnets made with the EC2 API in that account, with a CIDR block of /26 or larger. Nothing is created in the VPC, so every connection of an SDDC is BROKEN.",
	"Free capacity, the Availability Zones and Regions that VMware offers, and the host types and core counts that fit together are not checked.",
	"Limits: 10 SDDCs that are not deleted, 20 clusters per SDDC and 2 to 16 hosts per cluster (1 for the type 1NODE). The newest 10 deleted SDDCs and the newest 500 tasks are kept. A request body has at most 64 KiB. Only the numbers for clusters and hosts come from VMware.",
	"The values of error_code and task_type are those of the simulator, because the official model does not list them.",
}

// Column and Action describe the console screen. A name in braces of a path or
// of a fixed value is filled from the organization, the selected SDDC or the row.
type Column struct {
	Field string `json:"field"`
	Label string `json:"label"`
}

type Action struct {
	ID     string            `json:"id"`
	Label  string            `json:"label"`
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Row    bool              `json:"row"`
	Fields []Field           `json:"fields"`
	Fixed  map[string]string `json:"fixed,omitempty"`
}

type Resource struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Path    string   `json:"path"`
	Items   string   `json:"items,omitempty"` // the member that has the rows, when the answer is not a list
	Key     string   `json:"key"`
	Parent  string   `json:"parent,omitempty"` // the resource whose rows fill {sddc} of the path
	Query   []Field  `json:"query"`
	Columns []Column `json:"columns"`
	Actions []Action `json:"actions"`
}

// served are the fields that a form can offer.
func served(fields []Field, without ...string) []Field {
	return slices.DeleteFunc(slices.Clone(fields), func(f Field) bool { return f.Unserved || slices.Contains(without, f.Name) })
}

// Resources describe the console screen.
func Resources() []Resource {
	id := Column{"id", "ID"}
	return []Resource{
		{ID: "sddcs", Label: "SDDCs", Path: orgPath + "/sddcs", Key: "id", Query: []Field{},
			Columns: []Column{{"name", "Name"}, id, {"sddc_state", "State"}, {"resource_config.region", "Region"}, {"resource_config.vpc_info.vpc_cidr", "Management CIDR"}, {"account_link_state", "Account link"}},
			Actions: []Action{
				{ID: "create", Label: "Create SDDC", Method: http.MethodPost, Path: orgPath + "/sddcs", Fields: served(sddcFields)},
				{ID: "rename", Label: "Rename", Method: http.MethodPatch, Path: sddcPath, Row: true, Fields: []Field{text("name").required()}},
				{ID: "delete", Label: "Delete", Method: http.MethodDelete, Path: sddcPath, Row: true, Fields: []Field{}}}},
		{ID: "clusters", Label: "Clusters", Path: sddcPath, Items: "resource_config.clusters", Key: "cluster_id", Parent: "sddcs", Query: []Field{},
			Columns: []Column{{"cluster_name", "Name"}, {"cluster_id", "ID"}, {"cluster_state", "State"}, {"esx_host_info.instance_type", "Host type"}, {"esx_host_list.length", "Hosts"}},
			Actions: []Action{
				{ID: "add-cluster", Label: "Add cluster", Method: http.MethodPost, Path: sddcPath + "/clusters", Fields: served(clusterFields)},
				{ID: "add-hosts", Label: "Add hosts", Method: http.MethodPost, Path: sddcPath + "/esxs?action=add", Row: true, Fields: served(esxFields, "cluster_id", "esxs"), Fixed: map[string]string{"cluster_id": "{cluster}"}},
				{ID: "remove-hosts", Label: "Remove hosts", Method: http.MethodPost, Path: sddcPath + "/esxs?action=remove", Row: true, Fields: served(esxFields, "cluster_id", "esxs"), Fixed: map[string]string{"cluster_id": "{cluster}"}},
				{ID: "delete-cluster", Label: "Delete cluster", Method: http.MethodDelete, Path: sddcPath + "/clusters/{cluster}", Row: true, Fields: []Field{}}}},
		{ID: "tasks", Label: "Tasks", Path: orgPath + "/tasks", Key: "id", Query: []Field{}, Actions: []Action{},
			Columns: []Column{{"task_type", "Type"}, id, {"status", "Status"}, {"error_message", "Reason"}, {"resource_id", "SDDC"}, {"created", "Created"}}},
		{ID: "accounts", Label: "Connected AWS accounts", Path: orgPath + "/account-link/connected-accounts", Key: "id", Query: []Field{}, Actions: []Action{},
			Columns: []Column{{"account_number", "Account"}, id, {"state", "State"}}},
		{ID: "subnets", Label: "Compatible subnets", Path: orgPath + "/account-link/compatible-subnets", Items: "vpc_map.*.subnets", Key: "subnet_id", Query: []Field{text("linkedAccountId").required(), text("region").required()}, Actions: []Action{},
			Columns: []Column{{"subnet_id", "Subnet"}, {"vpc_id", "VPC"}, {"availability_zone", "Availability Zone"}, {"subnet_cidr_block", "CIDR"}, {"compatible", "Compatible"}, {"note", "Note"}}},
		{ID: "connections", Label: "SDDC connections", Path: orgPath + "/account-link/sddc-connections", Key: "id", Query: []Field{}, Actions: []Action{},
			Columns: []Column{{"sddc_id", "SDDC"}, {"subnet_id", "Subnet"}, {"vpc_id", "VPC"}, {"subnet_availability_zone", "Availability Zone"}, {"state", "State"}}},
	}
}

// Operations names the served operations as the official Go client does.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		names = append(names, o.Name)
	}
	return names
}

var braces = regexp.MustCompile(`\{([^{}]+)\}`)

func (f Field) schema() map[string]any {
	schema := map[string]any{"type": f.Type}
	if len(f.Enum) > 0 {
		schema["enum"] = f.Enum
	}
	if f.Type == "object" {
		maps.Copy(schema, objectSchema(f.Fields))
	}
	if f.List {
		return map[string]any{"type": "array", "items": schema}
	}
	return schema
}

func objectSchema(fields []Field) map[string]any {
	properties, required := map[string]any{}, []string{}
	for _, f := range served(fields) {
		properties[f.Name] = f.schema()
		if f.Required {
			required = append(required, f.Name)
		}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

// Reference describes the served operations as an OpenAPI document below base.
func Reference(base string) map[string]any {
	paths := map[string]map[string]any{}
	for _, o := range operations {
		parameters := []any{}
		for _, name := range braces.FindAllStringSubmatch(o.Path, -1) {
			parameters = append(parameters, map[string]any{"name": name[1], "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
		}
		for _, f := range served(o.Query) {
			parameters = append(parameters, map[string]any{"name": f.Name, "in": "query", "required": f.Required, "schema": f.schema()})
		}
		about := map[string]any{"operationId": o.Name, "summary": o.Name, "parameters": parameters,
			"responses": map[string]any{"default": map[string]any{"description": "The answer of the simulator. An error has the members status, path, retryable, error_code and error_messages."}}}
		if len(o.Body) > 0 {
			about["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": objectSchema(o.Body)}}}
		}
		if paths[o.Path] == nil {
			paths[o.Path] = map[string]any{}
		}
		paths[o.Path][strings.ToLower(o.Method)] = about
	}
	return map[string]any{"openapi": "3.1.0", "servers": []any{map[string]any{"url": base}}, "paths": paths,
		"info": map[string]any{"title": "VMware Cloud on AWS", "version": "vmc/api", "description": strings.Join(Bounds, "\n\n")}}
}

// find returns the operation for a path that is split at its slashes. Without
// one it says why: the official API has it but the simulator refuses it, it
// takes another method, or it does not exist.
func find(method string, segments []string) (*operation, map[string]string, error) {
	for _, group := range []struct {
		names  []string
		reason string
	}{{needsSDDC, "The operation needs a running vCenter Server, NSX or ESXi host. " + nothingRuns}, {notServed, "TenkaCloud Simulator does not serve this operation of VMware Cloud on AWS."}} {
		for _, name := range group.names {
			verb, path, _ := strings.Cut(name, " ")
			if _, ok := match(path, segments); ok && verb == method {
				return nil, nil, &fault{http.StatusNotImplemented, "NOT_SUPPORTED", group.reason}
			}
		}
	}
	found := error(&fault{http.StatusNotFound, "NOT_FOUND", "The API has no such path."})
	for i := range operations {
		values, ok := match(operations[i].Path, segments)
		if ok && operations[i].Method == method {
			return &operations[i], values, nil
		} else if ok {
			found = &fault{http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "The path does not take the method " + method + "."}
		}
	}
	return nil, nil, found
}

func match(template string, segments []string) (map[string]string, bool) {
	parts, values := strings.Split(strings.TrimPrefix(template, "/"), "/"), map[string]string{}
	if len(parts) != len(segments) {
		return nil, false
	}
	for i, part := range parts {
		if name := braces.FindStringSubmatch(part); name != nil {
			values[name[1]] = segments[i]
		} else if part != segments[i] {
			return nil, false
		}
	}
	return values, true
}
