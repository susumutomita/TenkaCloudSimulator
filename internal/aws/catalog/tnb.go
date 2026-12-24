package catalog

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Telco Network Builder onboards CSAR packages: a function package carries a
// VNFD and a network package an NSD, both TOSCA documents of the documented
// tnb_simple_yaml_1_0 templates. The archive and its descriptor are kept in
// aws_tnb_package_content beside the package row. Network instances and
// network operations are rows of aws_catalog_resources; no network is
// instantiated, so every recorded operation has already FAILED.
const tnbModel = "tnb"

const tnbSchema = `
CREATE TABLE IF NOT EXISTS aws_tnb_package_content(
 arn TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 archive BLOB NOT NULL,
 descriptor TEXT NOT NULL);
`

const (
	// Documented quotas, "Service quotas for AWS TNB", each supported Region.
	tnbFunctionPackages = 200
	tnbNetworkPackages  = 40
	tnbNetworkInstances = 800
	// Simulator bounds, stated in the service Bounds.
	tnbArchiveEntries  = 1000
	tnbOperationLimit  = 1000
	tnbDescriptorBytes = 64 << 10
	tnbToscaVersion    = "tnb_simple_yaml_1_0"
	tnbNodePrefix      = "tosca.nodes.AWS."
	tnbVNFType         = "tosca.nodes.AWS.VNF"
	tnbHelmType        = "tosca.nodes.AWS.Artifacts.Helm"
	tnbNSType          = "tosca.nodes.AWS.NS"
	tnbNotInstantiated = "NOT_INSTANTIATED"
	tnbInstanceKind    = "networkInstance"
	tnbFunctionKind    = "functionPackage"
	tnbNetworkKind     = "networkPackage"
	tnbOperationKind   = "networkOperation"
)

var (
	tnbUUID    = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	tnbVersion = regexp.MustCompile(`^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}`)
	// The node types the NSD template page lists.
	tnbNSDNodes = map[string]bool{}
)

func init() {
	for _, name := range []string{"NS", "Compute.EKS", "Compute.EKS.AuthRole", "Compute.EKSManagedNode", "Compute.EKSSelfManagedNode",
		"Compute.PlacementGroup", "Compute.UserData", "Networking.SecurityGroup", "Networking.SecurityGroupEgressRule",
		"Networking.SecurityGroupIngressRule", "Resource.Import", "Networking.ENI", "HookExecution", "Networking.InternetGateway",
		"Networking.RouteTable", "Networking.Subnet", "Deployment.VNFDeployment", "Networking.VPC", "Networking.NATGateway",
		"Networking.Route", "Store.SSMParameters", "HookDefinition.Bash"} {
		tnbNSDNodes[tnbNodePrefix+name] = true
	}
}

func (e *Engine) tnbInit() error {
	_, err := e.store.db.Exec(tnbSchema)
	return err
}

func tnbTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

func tnbList(value any) []any {
	items, _ := value.([]any)
	return items
}

func tnbInvalid(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

// tnbDescriptor is a parsed and validated VNFD or NSD.
type tnbDescriptor struct {
	text      string
	id        string
	name      string
	version   string
	provider  string
	vnfds     []string
	overrides []any
}

// tnbArchive reads a CSAR zip and returns its descriptor text and the paths
// it holds. The descriptor is the file TOSCA-Metadata/TOSCA.meta names as
// Entry-Definitions, or else the archive's only .yaml or .yml file.
func tnbArchive(data []byte) (string, map[string]bool, error) {
	if len(data) == 0 {
		return "", nil, tnbInvalid("The package file is empty.")
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", nil, tnbInvalid("The package file is not a .zip archive.")
	}
	if len(reader.File) > tnbArchiveEntries {
		return "", nil, tnbInvalid("The package holds more than %d entries.", tnbArchiveEntries)
	}
	paths := map[string]bool{}
	byName := map[string]*zip.File{}
	var yamls []string
	for _, file := range reader.File {
		name := file.Name
		clean := path.Clean(name)
		if name == "" || strings.HasPrefix(name, "/") || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(name, "\\") {
			return "", nil, tnbInvalid("The package holds an entry outside the archive root: %q.", name)
		}
		paths[clean] = true
		for dir := path.Dir(clean); dir != "." && dir != "/"; dir = path.Dir(dir) {
			paths[dir] = true
		}
		if file.FileInfo().IsDir() {
			continue
		}
		byName[clean] = file
		if ext := strings.ToLower(path.Ext(clean)); ext == ".yaml" || ext == ".yml" {
			yamls = append(yamls, clean)
		}
	}
	entry := ""
	if meta, ok := byName["TOSCA-Metadata/TOSCA.meta"]; ok {
		text, err := tnbRead(meta, tnbDescriptorBytes)
		if err != nil {
			return "", nil, err
		}
		for _, line := range strings.Split(text, "\n") {
			key, value, found := strings.Cut(line, ":")
			if found && strings.TrimSpace(key) == "Entry-Definitions" {
				entry = path.Clean(strings.TrimSpace(value))
			}
		}
		if entry == "" {
			return "", nil, tnbInvalid("TOSCA-Metadata/TOSCA.meta names no Entry-Definitions.")
		}
	} else if len(yamls) == 1 {
		entry = yamls[0]
	} else {
		return "", nil, tnbInvalid("The package needs TOSCA-Metadata/TOSCA.meta or exactly one .yaml descriptor.")
	}
	file, ok := byName[entry]
	if !ok {
		return "", nil, tnbInvalid("The descriptor %s is not in the package.", entry)
	}
	text, err := tnbRead(file, tnbDescriptorBytes)
	if err != nil {
		return "", nil, err
	}
	return text, paths, nil
}

func tnbRead(file *zip.File, limit int64) (string, error) {
	handle, err := file.Open()
	if err != nil {
		return "", tnbInvalid("The package entry %s cannot be read.", file.Name)
	}
	defer handle.Close()
	data, err := io.ReadAll(io.LimitReader(handle, limit+1))
	if err != nil {
		return "", tnbInvalid("The package entry %s cannot be read.", file.Name)
	}
	if int64(len(data)) > limit {
		return "", tnbInvalid("The package entry %s is larger than %d bytes.", file.Name, limit)
	}
	if !utf8.Valid(data) {
		return "", tnbInvalid("The package entry %s is not UTF-8 text.", file.Name)
	}
	return string(data), nil
}

// tnbYAML decodes one YAML document into string-keyed maps.
func tnbYAML(text string) (map[string]any, error) {
	decoder := yaml.NewDecoder(strings.NewReader(text))
	var node yaml.Node
	if err := decoder.Decode(&node); err != nil {
		return nil, tnbInvalid("The descriptor is not valid YAML.")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, tnbInvalid("The descriptor must hold exactly one YAML document.")
	}
	var value any
	if err := node.Decode(&value); err != nil {
		return nil, tnbInvalid("The descriptor is not valid YAML.")
	}
	document, ok := value.(map[string]any)
	if !ok {
		return nil, tnbInvalid("The descriptor must be a YAML mapping.")
	}
	return document, nil
}

func tnbText(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || text == "" {
		return "", false
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return text, true
}

// tnbNodes returns topology_template.node_templates and the overrides made
// from topology_template.inputs.
func tnbNodes(document map[string]any) (map[string]map[string]any, []any, error) {
	if document["tosca_definitions_version"] != tnbToscaVersion {
		return nil, nil, tnbInvalid("tosca_definitions_version must be %s.", tnbToscaVersion)
	}
	topology, ok := document["topology_template"].(map[string]any)
	if !ok {
		return nil, nil, tnbInvalid("The descriptor needs a topology_template.")
	}
	templates, ok := topology["node_templates"].(map[string]any)
	if !ok || len(templates) == 0 {
		return nil, nil, tnbInvalid("topology_template needs node_templates.")
	}
	nodes := map[string]map[string]any{}
	for name, value := range templates {
		node, ok := value.(map[string]any)
		if _, typed := node["type"].(string); !ok || !typed {
			return nil, nil, tnbInvalid("The node template %s needs a type.", name)
		}
		nodes[name] = node
	}
	overrides := []any{}
	if inputs, present := topology["inputs"]; present {
		params, ok := inputs.(map[string]any)
		if !ok {
			return nil, nil, tnbInvalid("topology_template.inputs must be a mapping.")
		}
		names := make([]string, 0, len(params))
		for name := range params {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			param, ok := params[name].(map[string]any)
			if !ok {
				return nil, nil, tnbInvalid("The input %s must be a mapping.", name)
			}
			override := map[string]any{"name": name}
			if value, has := param["default"]; has {
				override["defaultValue"] = fmt.Sprint(value)
			}
			overrides = append(overrides, override)
		}
	}
	return nodes, overrides, nil
}

// tnbDescriptorProperties checks the documented properties of an AWS.VNF or
// AWS.NS node: descriptor_id, descriptor_version and descriptor_name.
func tnbDescriptorProperties(name string, node map[string]any) (map[string]any, error) {
	props, ok := node["properties"].(map[string]any)
	if !ok {
		return nil, tnbInvalid("The node %s needs properties.", name)
	}
	if id, _ := props["descriptor_id"].(string); !tnbUUID.MatchString(id) {
		return nil, tnbInvalid("descriptor_id of %s must be a lowercase UUID.", name)
	}
	if version, _ := props["descriptor_version"].(string); !tnbVersion.MatchString(version) {
		return nil, tnbInvalid("descriptor_version of %s must start with three dot-separated numbers.", name)
	}
	if _, ok := tnbText(props["descriptor_name"]); !ok {
		return nil, tnbInvalid("descriptor_name of %s is required.", name)
	}
	return props, nil
}

// tnbParseVNFD validates a function package against the VNFD template.
func tnbParseVNFD(data []byte) (*tnbDescriptor, error) {
	text, paths, err := tnbArchive(data)
	if err != nil {
		return nil, err
	}
	document, err := tnbYAML(text)
	if err != nil {
		return nil, err
	}
	nodes, overrides, err := tnbNodes(document)
	if err != nil {
		return nil, err
	}
	var vnf string
	for name, node := range nodes {
		switch node["type"] {
		case tnbVNFType:
			if vnf != "" {
				return nil, tnbInvalid("A VNFD holds one tosca.nodes.AWS.VNF node.")
			}
			vnf = name
		case tnbHelmType:
			props, _ := node["properties"].(map[string]any)
			implementation, _ := tnbText(props["implementation"])
			dir := path.Clean(implementation)
			if implementation == "" || !paths[dir] || dir == "." || strings.HasPrefix(dir, "..") || strings.HasPrefix(dir, "/") {
				return nil, tnbInvalid("The Helm node %s must name a directory of the package as implementation.", name)
			}
		default:
			return nil, tnbInvalid("The node %s has type %v; a VNFD holds AWS.VNF and AWS.Artifacts.Helm nodes.", name, node["type"])
		}
	}
	if vnf == "" {
		return nil, tnbInvalid("A VNFD needs a tosca.nodes.AWS.VNF node.")
	}
	props, err := tnbDescriptorProperties(vnf, nodes[vnf])
	if err != nil {
		return nil, err
	}
	provider, ok := tnbText(props["provider"])
	if !ok {
		return nil, tnbInvalid("provider of %s is required.", vnf)
	}
	requirements, _ := nodes[vnf]["requirements"].(map[string]any)
	helm, _ := requirements["helm"].(string)
	if node, ok := nodes[helm]; !ok || node["type"] != tnbHelmType {
		return nil, tnbInvalid("requirements.helm of %s must name an AWS.Artifacts.Helm node.", vnf)
	}
	return &tnbDescriptor{text: text, id: props["descriptor_id"].(string), name: props["descriptor_name"].(string),
		version: props["descriptor_version"].(string), provider: provider, overrides: overrides}, nil
}

// tnbParseNSD validates a network package against the NSD template.
func tnbParseNSD(data []byte) (*tnbDescriptor, error) {
	text, _, err := tnbArchive(data)
	if err != nil {
		return nil, err
	}
	document, err := tnbYAML(text)
	if err != nil {
		return nil, err
	}
	nodes, overrides, err := tnbNodes(document)
	if err != nil {
		return nil, err
	}
	var ns string
	for name, node := range nodes {
		kind, _ := node["type"].(string)
		if !tnbNSDNodes[kind] {
			return nil, tnbInvalid("The node %s has type %s, which the NSD template does not list.", name, kind)
		}
		if kind == tnbNSType {
			if ns != "" {
				return nil, tnbInvalid("An NSD holds one tosca.nodes.AWS.NS node.")
			}
			ns = name
		}
	}
	if ns == "" {
		return nil, tnbInvalid("An NSD needs a tosca.nodes.AWS.NS node.")
	}
	props, err := tnbDescriptorProperties(ns, nodes[ns])
	if err != nil {
		return nil, err
	}
	out := &tnbDescriptor{text: text, id: props["descriptor_id"].(string), name: props["descriptor_name"].(string),
		version: props["descriptor_version"].(string), overrides: overrides}
	if imports, present := document["vnfds"]; present {
		list, ok := imports.([]any)
		if !ok {
			return nil, tnbInvalid("vnfds must be a list.")
		}
		seen := map[string]bool{}
		for _, item := range list {
			entry, _ := item.(map[string]any)
			id, _ := entry["descriptor_id"].(string)
			if !tnbUUID.MatchString(id) {
				return nil, tnbInvalid("Each vnfds entry needs a descriptor_id that is a lowercase UUID.")
			}
			if _, ok := tnbText(entry["namespace"]); !ok {
				return nil, tnbInvalid("Each vnfds entry needs a namespace.")
			}
			if seen[id] {
				return nil, tnbInvalid("The vnfds entry %s is repeated.", id)
			}
			seen[id] = true
			out.vnfds = append(out.vnfds, id)
		}
	}
	return out, nil
}

// ---- Package rows ----

func (q *request) tnbARN(resource, id string) string {
	return "arn:aws:tnb:" + q.region + ":" + q.e.cfg.Account + ":" + resource + "/" + id
}

func tnbMissing(id string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The resource %s does not exist.", id)}
}

// tnbRow authorizes the operation on the row of a kind that an input member
// names, then reads it.
func (q *request) tnbRow(kind, member string) (row, error) {
	id := dataText(q.input[member])
	arn := q.formatARN(q.b.spec.resource(kind), id, id, nil)
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	r, err := findARN(q.readStore(), tnbModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Kind != kind {
		return row{}, tnbMissing(id)
	}
	return r, err
}

// tnbFresh reads a row again in the write transaction; a row deleted since,
// or replaced by another one, is missing.
func tnbFresh(tx *sql.Tx, seen row) (row, error) {
	fresh, err := findARN(tx, tnbModel, seen.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && fresh.Seq != seen.Seq {
		return row{}, tnbMissing(seen.ID)
	}
	return fresh, err
}

// tnbDeployable refuses a network package a network instance cannot use.
func tnbDeployable(pkg row) error {
	if pkg.Document["nsdOnboardingState"] != "ONBOARDED" || pkg.Document["nsdOperationalState"] != "ENABLED" {
		return tnbInvalid("A network instance needs an onboarded and enabled network package.")
	}
	return nil
}

func tnbMeta(document map[string]any) map[string]any {
	meta, _ := document["metadata"].(map[string]any)
	copied := map[string]any{}
	for k, v := range meta {
		copied[k] = v
	}
	return copied
}

func (q *request) tnbOnboard(validateOnly bool) (map[string]any, error) {
	network := strings.Contains(q.op.Name, "Network")
	kind, member := tnbFunctionKind, "vnfPkgId"
	if network {
		kind, member = tnbNetworkKind, "nsdInfoId"
	}
	pkg, err := q.tnbRow(kind, member)
	if err != nil {
		return nil, err
	}
	data, _ := q.input["file"].([]byte)
	var descriptor *tnbDescriptor
	if network {
		descriptor, err = tnbParseNSD(data)
	} else {
		descriptor, err = tnbParseVNFD(data)
	}
	if err != nil {
		return nil, err
	}
	state := "onboardingState"
	if network {
		state = "nsdOnboardingState"
	}
	if pkg.Document[state] != "CREATED" {
		return nil, tnbInvalid("The package %s already has onboarded content.", pkg.ID)
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		fresh, err := tnbFresh(tx, pkg)
		if err != nil {
			return err
		}
		if fresh.Document[state] != "CREATED" {
			return tnbInvalid("The package %s already has onboarded content.", pkg.ID)
		}
		meta := tnbMeta(fresh.Document)
		if network {
			ids, err := q.tnbFunctionIDs(tx, descriptor.vnfds)
			if err != nil {
				return err
			}
			meta["nsd"] = map[string]any{"overrides": descriptor.overrides}
			out = map[string]any{"arn": fresh.ARN, "id": fresh.ID, "nsdId": descriptor.id, "nsdName": descriptor.name, "nsdVersion": descriptor.version,
				"vnfPkgIds": ids, "metadata": map[string]any{"nsd": meta["nsd"]}}
			if validateOnly {
				return nil
			}
			fresh.Document["nsdId"], fresh.Document["nsdName"], fresh.Document["nsdVersion"], fresh.Document["vnfPkgIds"] = descriptor.id, descriptor.name, descriptor.version, ids
			fresh.Document["nsdOnboardingState"] = "ONBOARDED"
			if err := q.tnbMarkFunctions(tx, ids); err != nil {
				return err
			}
		} else {
			if err := q.tnbUniqueVNFD(tx, fresh, descriptor.id); err != nil {
				return err
			}
			meta["vnfd"] = map[string]any{"overrides": descriptor.overrides}
			out = map[string]any{"id": fresh.ID, "vnfdId": descriptor.id, "vnfdVersion": descriptor.version, "vnfProvider": descriptor.provider,
				"vnfProductName": descriptor.name, "metadata": map[string]any{"vnfd": meta["vnfd"]}}
			if validateOnly {
				return nil
			}
			fresh.Document["vnfdId"], fresh.Document["vnfdVersion"], fresh.Document["vnfProvider"], fresh.Document["vnfProductName"] = descriptor.id, descriptor.version, descriptor.provider, descriptor.name
			fresh.Document["onboardingState"] = "ONBOARDED"
		}
		meta["lastModified"] = tnbTime(q.now())
		fresh.Document["metadata"] = meta
		if err := updateRow(tx, fresh); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_tnb_package_content(arn,region,archive,descriptor) VALUES(?,?,?,?)", fresh.ARN, fresh.Region, data, descriptor.text))
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func tnbPut(q *request) (map[string]any, error)      { return q.tnbOnboard(false) }
func tnbValidate(q *request) (map[string]any, error) { return q.tnbOnboard(true) }

// tnbUniqueVNFD refuses a VNFD whose descriptor_id another onboarded
// function package of the Region already carries, so that a network
// package's vnfds entry names exactly one function package.
func (q *request) tnbUniqueVNFD(tx *sql.Tx, self row, id string) error {
	packages, err := list(tx, tnbModel, q.region, tnbFunctionKind, "")
	if err != nil {
		return err
	}
	for _, other := range packages {
		if other.ARN != self.ARN && other.Document["vnfdId"] == id {
			return tnbInvalid("The function package %s already carries the VNFD %s.", other.ID, id)
		}
	}
	return nil
}

// tnbFunctionIDs resolves the vnfds descriptor IDs of an NSD to the onboarded
// function packages of the Region.
func (q *request) tnbFunctionIDs(tx *sql.Tx, vnfds []string) ([]any, error) {
	packages, err := list(tx, tnbModel, q.region, tnbFunctionKind, "")
	if err != nil {
		return nil, err
	}
	ids := []any{}
	for _, want := range vnfds {
		found := ""
		for _, pkg := range packages {
			if pkg.Document["vnfdId"] == want && pkg.Document["onboardingState"] == "ONBOARDED" {
				found = pkg.ID
			}
		}
		if found == "" {
			return nil, tnbInvalid("No onboarded function package of this Region carries the VNFD %s.", want)
		}
		ids = append(ids, found)
	}
	return ids, nil
}

// tnbMarkFunctions sets the function packages an onboarded network package
// references to IN_USE.
func (q *request) tnbMarkFunctions(tx *sql.Tx, ids []any) error {
	for _, id := range ids {
		pkg, err := findBy(tx, tnbModel, q.region, tnbFunctionKind, "", dataText(id), "id")
		if err != nil {
			return err
		}
		if pkg.Document["usageState"] != "IN_USE" {
			pkg.Document["usageState"] = "IN_USE"
			if err := updateRow(tx, pkg); err != nil {
				return err
			}
		}
	}
	return nil
}

// tnbRecountFunctions recomputes IN_USE for function packages after a
// network package that referenced them is deleted.
func (q *request) tnbRecountFunctions(tx *sql.Tx, ids []any) error {
	networks, err := list(tx, tnbModel, q.region, tnbNetworkKind, "")
	if err != nil {
		return err
	}
	for _, id := range ids {
		used := false
		for _, network := range networks {
			for _, ref := range tnbList(network.Document["vnfPkgIds"]) {
				used = used || ref == id
			}
		}
		pkg, err := findBy(tx, tnbModel, q.region, tnbFunctionKind, "", dataText(id), "id")
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		state := map[bool]string{true: "IN_USE", false: "NOT_IN_USE"}[used]
		if pkg.Document["usageState"] != state {
			pkg.Document["usageState"] = state
			if err := updateRow(tx, pkg); err != nil {
				return err
			}
		}
	}
	return nil
}

// tnbEnableOnboarded refuses enabling a package without onboarded content.
func tnbEnableOnboarded(document, supplied map[string]any) error {
	if supplied["operationalState"] == "ENABLED" && document["onboardingState"] != "ONBOARDED" ||
		supplied["nsdOperationalState"] == "ENABLED" && document["nsdOnboardingState"] != "ONBOARDED" {
		return tnbInvalid("Only a package with onboarded content can be enabled.")
	}
	return nil
}

// tnbDeletePackage removes a DISABLED package that is not in use, with its content.
func tnbDeletePackage(q *request) (map[string]any, error) {
	network := strings.Contains(q.op.Name, "Network")
	kind, member, operational, usage := tnbFunctionKind, "vnfPkgId", "operationalState", "usageState"
	if network {
		kind, member, operational, usage = tnbNetworkKind, "nsdInfoId", "nsdOperationalState", "nsdUsageState"
	}
	pkg, err := q.tnbRow(kind, member)
	if err != nil {
		return nil, err
	}
	if pkg.Document[operational] != "DISABLED" {
		return nil, tnbInvalid("To delete a package, it must be disabled.")
	}
	if pkg.Document[usage] == "IN_USE" {
		return nil, tnbInvalid("The package %s is in use and cannot be deleted.", pkg.ID)
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := deleteRow(tx, pkg); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_tnb_package_content WHERE arn=?", pkg.ARN); err != nil {
			return err
		}
		if network {
			return q.tnbRecountFunctions(tx, tnbList(pkg.Document["vnfPkgIds"]))
		}
		return nil
	})
	return map[string]any{}, err
}

// tnbContent returns a package's archive or descriptor.
func tnbContent(q *request) (map[string]any, error) {
	network := strings.Contains(q.op.Name, "Network")
	kind, member, state := tnbFunctionKind, "vnfPkgId", "onboardingState"
	if network {
		kind, member, state = tnbNetworkKind, "nsdInfoId", "nsdOnboardingState"
	}
	pkg, err := q.tnbRow(kind, member)
	if err != nil {
		return nil, err
	}
	if pkg.Document[state] != "ONBOARDED" {
		return nil, tnbInvalid("The package %s has no onboarded content.", pkg.ID)
	}
	var archive []byte
	var descriptor string
	if err := q.readStore().QueryRow("SELECT archive,descriptor FROM aws_tnb_package_content WHERE arn=?", pkg.ARN).Scan(&archive, &descriptor); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetSolFunctionPackageContent":
		return map[string]any{"contentType": "application/zip", "packageContent": archive}, nil
	case "GetSolNetworkPackageContent":
		return map[string]any{"contentType": "application/zip", "nsdContent": archive}, nil
	case "GetSolFunctionPackageDescriptor":
		return map[string]any{"contentType": "text/plain", "vnfd": []byte(descriptor)}, nil
	default:
		return map[string]any{"contentType": "text/plain", "nsd": []byte(descriptor)}, nil
	}
}

// ---- Network instances ----

func tnbCheckTags(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for key, value := range tags {
		if strings.HasPrefix(key, "aws:") || utf8.RuneCountInString(key) < 1 || utf8.RuneCountInString(key) > 128 {
			return tnbInvalid("Tag keys have 1 to 128 characters and can't start with aws:.")
		}
		text, _ := value.(string)
		for _, r := range key + text {
			if unicode.IsControl(r) {
				return tnbInvalid("Tags can't contain control characters.")
			}
		}
	}
	for _, member := range []string{"nsName", "nsDescription"} {
		if text, ok := input[member].(string); ok {
			for _, r := range text {
				if unicode.IsControl(r) {
					return tnbInvalid("%s can't contain control characters.", member)
				}
			}
		}
	}
	return nil
}

func (q *request) tnbTags() map[string]string {
	if given, ok := q.input["tags"]; ok {
		return q.tagsFrom("TagMap", given)
	}
	return map[string]string{}
}

func tnbCreateInstance(q *request) (map[string]any, error) {
	id, err := newID("hex:17:ni-", "")
	if err != nil {
		return nil, err
	}
	arn := q.tnbARN("network-instance", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	pkg, err := q.tnbRow(tnbNetworkKind, "nsdInfoId")
	if err != nil {
		return nil, err
	}
	if err := tnbDeployable(pkg); err != nil {
		return nil, err
	}
	tags := q.tnbTags()
	description, _ := q.input["nsDescription"].(string)
	now := tnbTime(q.now())
	document := map[string]any{"arn": arn, "id": id, "nsInstanceName": q.input["nsName"], "nsInstanceDescription": description,
		"nsdInfoId": pkg.ID, "nsdId": pkg.Document["nsdId"], "nsState": tnbNotInstantiated,
		"metadata": map[string]any{"createdAt": now, "lastModified": now}}
	err = q.commit(func(tx *sql.Tx) error {
		fresh, err := tnbFresh(tx, pkg)
		if err != nil {
			return err
		}
		if err := tnbDeployable(fresh); err != nil {
			return err
		}
		count, err := countKind(tx, tnbModel, q.region, tnbInstanceKind, "")
		if err != nil {
			return err
		}
		if count >= tnbNetworkInstances {
			return &fault{kind: "limit", message: fmt.Sprintf("A Region holds at most %d network instances.", tnbNetworkInstances)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := insertRow(tx, row{Service: tnbModel, Region: q.region, Kind: tnbInstanceKind, ID: id, Name: dataText(q.input["nsName"]), ARN: arn, Document: document, Tags: tags, Seq: seq}); err != nil {
			return err
		}
		if fresh.Document["nsdUsageState"] != "IN_USE" {
			fresh.Document["nsdUsageState"] = "IN_USE"
			return updateRow(tx, fresh)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"arn": arn, "id": id, "nsInstanceName": q.input["nsName"], "nsdInfoId": pkg.ID}
	if len(tags) > 0 {
		out["tags"] = q.input["tags"]
	}
	return out, nil
}

// tnbDeleteInstance removes a network instance that was never instantiated,
// with its operation records: in ETSI SOL005 a terminated network service is
// NOT_INSTANTIATED again.
func tnbDeleteInstance(q *request) (map[string]any, error) {
	instance, err := q.tnbRow(tnbInstanceKind, "nsInstanceId")
	if err != nil {
		return nil, err
	}
	if instance.Document["nsState"] != tnbNotInstantiated {
		return nil, tnbInvalid("To delete a network instance, it must be terminated.")
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := deleteRow(tx, instance); err != nil {
			return err
		}
		operations, err := list(tx, tnbModel, q.region, tnbOperationKind, "")
		if err != nil {
			return err
		}
		for _, operation := range operations {
			if operation.Document["nsInstanceId"] != instance.ID {
				continue
			}
			if err := deleteRow(tx, operation); err != nil {
				return err
			}
		}
		instances, err := list(tx, tnbModel, q.region, tnbInstanceKind, "")
		if err != nil {
			return err
		}
		package_ := dataText(instance.Document["nsdInfoId"])
		for _, other := range instances {
			if other.Document["nsdInfoId"] == package_ {
				return nil
			}
		}
		pkg, err := findBy(tx, tnbModel, q.region, tnbNetworkKind, "", package_, "id")
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pkg.Document["nsdUsageState"] = "NOT_IN_USE"
		return updateRow(tx, pkg)
	})
	return map[string]any{}, err
}

// ---- Network operations ----

// tnbCheckUpdate requires the member the update type documents and refuses
// the one that belongs to the other type.
func tnbCheckUpdate(input map[string]any) error {
	for _, pair := range [][2]string{{"UPDATE_NS", "updateNs"}, {"MODIFY_VNF_INFORMATION", "modifyVnfInfoData"}} {
		if _, sent := input[pair[1]]; sent != (input["updateType"] == pair[0]) {
			return tnbInvalid("%s is required for the update type %s and only accepted with it.", pair[1], pair[0])
		}
	}
	return tnbCheckTags(input)
}

// tnbOperate records an instantiation, update or termination. The simulator
// runs no EKS, VPC or Helm deployment, so the record is written once, already
// ended as FAILED with that reason and without tasks, and the network
// instance stays NOT_INSTANTIATED.
func tnbOperate(q *request) (map[string]any, error) {
	dryRun, _ := q.input["dryRun"].(bool)
	instance, err := q.tnbRow(tnbInstanceKind, "nsInstanceId")
	if dryRun {
		return nil, dryRunAnswer(err)
	}
	if err != nil {
		return nil, err
	}
	if modify, ok := q.input["modifyVnfInfoData"].(map[string]any); ok {
		// Only a deployment creates function instances, so none can exist.
		function := dataText(modify["vnfInstanceId"])
		if err := q.authorize(q.tnbARN("function-instance", function)); err != nil {
			return nil, err
		}
		return nil, tnbMissing(function)
	}
	id, err := newID("hex:17:no-", "")
	if err != nil {
		return nil, err
	}
	res, now := q.b.spec.resource(tnbOperationKind), tnbTime(q.now())
	metadata := map[string]any{"createdAt": now, "lastModified": now}
	r := row{Service: tnbModel, Region: q.region, Kind: tnbOperationKind, ID: id, Name: id, ARN: q.formatARN(res, id, id, nil), Tags: q.tnbTags()}
	r.Document = map[string]any{"arn": r.ARN, "id": id, "nsInstanceId": instance.ID, "operationState": "FAILED", "tasks": []any{}, "metadata": metadata}
	target := ""
	var detail string
	switch q.op.Name {
	case "InstantiateSolNetworkInstance":
		r.Document["lcmOperationType"] = "INSTANTIATE"
		used := map[string]any{"nsdInfoId": instance.Document["nsdInfoId"]}
		if params, ok := q.input["additionalParamsForNs"]; ok {
			used["additionalParamsForNs"] = stored(params)
		}
		metadata["instantiateMetadata"] = used
		detail = "No Amazon EKS cluster, VPC or Helm release was created"
	case "UpdateSolNetworkInstance":
		update := q.input["updateNs"].(map[string]any)
		target = dataText(update["nsdInfoId"])
		r.Document["lcmOperationType"], r.Document["updateType"] = "UPDATE", q.input["updateType"]
		metadata["updateNsMetadata"], metadata["nsdInfoId"] = stored(update), target
		detail = "Only an instantiated network instance can be updated"
	default:
		r.Document["lcmOperationType"] = "TERMINATE"
		detail = "There was nothing to terminate"
	}
	r.Document["error"] = map[string]any{"title": "No infrastructure is deployed",
		"detail": detail + ": the simulator deploys no infrastructure, and the network instance " + instance.ID + " stays " + tnbNotInstantiated + "."}
	err = q.commit(func(tx *sql.Tx) error {
		fresh, err := tnbFresh(tx, instance)
		if err != nil {
			return err
		}
		if target != "" {
			pkg, err := findBy(tx, tnbModel, q.region, tnbNetworkKind, "", target, "id")
			if errors.Is(err, sql.ErrNoRows) {
				return tnbMissing(target)
			}
			if err != nil {
				return err
			}
			if err := tnbDeployable(pkg); err != nil {
				return err
			}
		}
		if err := insertNewResource(tx, res, &r, nil); err != nil {
			return err
		}
		meta := tnbMeta(fresh.Document)
		meta["lastModified"] = now
		fresh.Document["metadata"], fresh.Document["lcmOpInfo"] = meta, map[string]any{"nsLcmOpOccId": id}
		return updateRow(tx, fresh)
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"nsLcmOpOccId": id}
	if len(r.Tags) > 0 {
		out["tags"] = q.input["tags"]
	}
	return out, nil
}

// tnbCancel refuses every recorded operation, because each has already ended.
func tnbCancel(q *request) (map[string]any, error) {
	operation, err := q.tnbRow(tnbOperationKind, "nsLcmOpOccId")
	if err != nil {
		return nil, err
	}
	return nil, tnbInvalid("The network operation %s is %s and can no longer be canceled.", operation.ID, operation.Document["operationState"])
}
