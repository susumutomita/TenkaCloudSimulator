package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// The AWS Control Catalog lists controls that AWS owns; no official operation
// lets a caller author one. The simulator has none of its own: they come only
// from a JSON file the operator names at start-up, and every control in it is
// operator-supplied synthetic data, never an AWS control definition.

const (
	// Local bounds of the operator file. They are the simulator's choice.
	controlCatalogFileLimit   = 1 << 20
	controlCatalogMaxControls = 500
	controlCatalogMaxDepth    = 16
	controlCatalogPageSize    = 20
)

// controlCatalogARN is the global Control Catalog form of a control ARN, the
// only form the operator file and EnableControl accept.
var controlCatalogARN = regexp.MustCompile(`^arn:aws:controlcatalog:::control/[0-9a-zA-Z_\-]+$`)

// ControlCatalog is the validated content of the operator's control file.
type ControlCatalog struct {
	controls []map[string]any            // decoded GetControlResponse values, sorted by Arn
	lists    map[string][]map[string]any // the other lists by their official operation, sorted by Arn
	byARN    map[string]map[string]any   // every entry of the file; the ARN tells its type
}

// LoadControlCatalog reads and validates the operator's control file.
func LoadControlCatalog(path string) (*ControlCatalog, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("Control Catalog file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Control Catalog file must be a regular file, not a link or device")
	}
	if info.Size() > controlCatalogFileLimit {
		return nil, fmt.Errorf("Control Catalog file is larger than %d bytes", controlCatalogFileLimit)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("Control Catalog file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, controlCatalogFileLimit+1))
	if err != nil {
		return nil, fmt.Errorf("Control Catalog file: %w", err)
	}
	return ParseControlCatalog(data)
}

// ParseControlCatalog validates the document of the operator file. Every
// control is checked against the official GetControl output shape of the
// pinned model and the rules its documentation states, and every domain,
// objective and common control against the summary shape of its official list.
func ParseControlCatalog(data []byte) (*ControlCatalog, error) {
	if len(data) > controlCatalogFileLimit {
		return nil, fmt.Errorf("Control Catalog file is larger than %d bytes", controlCatalogFileLimit)
	}
	if err := controlCatalogStrict(data); err != nil {
		return nil, fmt.Errorf("Control Catalog file is not valid: %w", err)
	}
	var document map[string]any
	reader := json.NewDecoder(bytes.NewReader(data))
	reader.UseNumber()
	if err := reader.Decode(&document); err != nil {
		return nil, fmt.Errorf("Control Catalog file is not valid: %w", err)
	}
	model, err := loadModel("controlcatalog")
	if err != nil {
		return nil, err
	}
	catalog := &ControlCatalog{byARN: map[string]map[string]any{}, lists: map[string][]map[string]any{}}
	if err := catalog.fill(model, document); err != nil {
		return nil, fmt.Errorf("Control Catalog file is not valid: %w", err)
	}
	return catalog, nil
}

// fill reads every list of the file. A list may refer to the lists before it.
func (c *ControlCatalog) fill(model *Model, document map[string]any) error {
	raw, ok := document["controls"]
	if !ok {
		return errors.New("controls must be a list")
	}
	var err error
	if c.controls, err = c.load(model, "controls", model.Operations["GetControl"].Output, raw, controlCatalogRules); err != nil {
		return err
	}
	delete(document, "controls")
	for _, list := range controlCatalogLists {
		raw, given := document[list.member]
		if !given {
			continue
		}
		element := model.shape(model.shape(model.Operations[list.op].Output).Members[list.output].Shape).Member.Shape
		if c.lists[list.op], err = c.load(model, list.member, element, raw, func(at string, item map[string]any) error { return c.belongs(at, item, list.parent) }); err != nil {
			return err
		}
		delete(document, list.member)
	}
	if len(document) > 0 {
		return fmt.Errorf("members %q are not part of the file", slices.Sorted(maps.Keys(document)))
	}
	return nil
}

// load decodes the elements of one list of the file against their official
// shape and the given rules, and returns them ordered by their unique ARN.
func (c *ControlCatalog) load(model *Model, member, shape string, raw any, rules func(at string, item map[string]any) error) ([]map[string]any, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a list", member)
	}
	if len(items) > controlCatalogMaxControls {
		return nil, fmt.Errorf("at most %d %s", controlCatalogMaxControls, member)
	}
	out := make([]map[string]any, 0, len(items))
	for i, item := range items {
		at := fmt.Sprintf("%s[%d]", member, i)
		d := &decoder{model: model}
		value, err := d.decode(shape, item, at, 0)
		if err != nil {
			return nil, err
		}
		entry := value.(map[string]any)
		if err := rules(at, entry); err != nil {
			return nil, err
		}
		arn := entry["Arn"].(string)
		if c.byARN[arn] != nil {
			return nil, fmt.Errorf("%s repeats %s", at, arn)
		}
		c.byARN[arn] = entry
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["Arn"].(string) < out[j]["Arn"].(string) })
	return out, nil
}

// controlCatalogList is an optional list of the operator file: the official
// operation and output member that answer it, the member of an element that
// names the entry above it, and the request path that filters by that entry.
type controlCatalogList struct{ member, op, output, parent, filter string }

// The order is the hierarchy: a common control supports an objective, which
// belongs to a domain.
var controlCatalogLists = []controlCatalogList{
	{member: "domains", op: "ListDomains", output: "Domains"},
	{member: "objectives", op: "ListObjectives", output: "Objectives", parent: "Domain", filter: "ObjectiveFilter.Domains"},
	{member: "commonControls", op: "ListCommonControls", output: "CommonControls", parent: "Objective", filter: "CommonControlFilter.Objectives"},
}

// belongs checks the global ARN form of an element and that it names an entry
// of the file above it: the parent, and the domain it shares with the parent.
func (c *ControlCatalog) belongs(at string, item map[string]any, parent string) error {
	if !strings.HasPrefix(item["Arn"].(string), "arn:aws:controlcatalog:::") {
		return fmt.Errorf("%s.Arn must have the global form arn:aws:controlcatalog:::<type>/<id>", at)
	}
	if parent == "" {
		return nil
	}
	arn, _ := lookupPath(item, parent+".Arn").(string)
	above := c.byARN[arn]
	if above == nil {
		return fmt.Errorf("%s.%s must name an entry of the file by its Arn", at, parent)
	}
	if lookupPath(item, parent+".Name") != above["Name"] {
		return fmt.Errorf("%s.%s must have the Name of %s", at, parent, arn)
	}
	if domain, ok := above["Domain"].(map[string]any); ok && (lookupPath(item, "Domain.Arn") != domain["Arn"] || lookupPath(item, "Domain.Name") != domain["Name"]) {
		return fmt.Errorf("%s.Domain must be the domain of %s", at, arn)
	}
	return nil
}

// controlCatalogRules checks what the shape cannot express: the global ARN
// form that ListControls returns, the documented relation between Scope and
// DeployableRegions, and parameter names that EnableControl uses as keys.
func controlCatalogRules(at string, control map[string]any) error {
	if !controlCatalogARN.MatchString(control["Arn"].(string)) {
		return fmt.Errorf("%s.Arn must have the global form arn:aws:controlcatalog:::control/<id>", at)
	}
	region := control["RegionConfiguration"].(map[string]any)
	regions, listed := region["DeployableRegions"].([]any)
	switch region["Scope"] {
	case "GLOBAL":
		if listed {
			return fmt.Errorf("%s: a GLOBAL control has no DeployableRegions", at)
		}
	case "REGIONAL":
		if len(regions) == 0 {
			return fmt.Errorf("%s: a REGIONAL control lists its DeployableRegions", at)
		}
	}
	if duplicateText(regions) {
		return fmt.Errorf("%s repeats a deployable Region", at)
	}
	params, _ := control["Parameters"].([]any)
	names := make([]any, 0, len(params))
	for _, p := range params {
		names = append(names, p.(map[string]any)["Name"])
	}
	if duplicateText(names) {
		return fmt.Errorf("%s repeats a parameter name", at)
	}
	return nil
}

func duplicateText(values []any) bool {
	seen := map[string]bool{}
	for _, v := range values {
		text, _ := v.(string)
		if seen[text] {
			return true
		}
		seen[text] = true
	}
	return false
}

// controlCatalogStrict refuses a repeated key in one object, nesting deeper
// than the local bound and anything after the one JSON document.
func controlCatalogStrict(data []byte) error {
	reader := json.NewDecoder(bytes.NewReader(data))
	if err := controlCatalogWalk(reader, 0); err != nil {
		return err
	}
	if _, err := reader.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the file must hold exactly one JSON document")
	}
	return nil
}

func controlCatalogWalk(reader *json.Decoder, depth int) error {
	if depth > controlCatalogMaxDepth {
		return errors.New("the document is nested too deeply")
	}
	token, err := reader.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for reader.More() {
		if delim == '{' {
			key, err := reader.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
		}
		if err := controlCatalogWalk(reader, depth+1); err != nil {
			return err
		}
	}
	_, err = reader.Token()
	return err
}

// control returns the operator control named by a Control Catalog ARN.
func (c *ControlCatalog) control(arn string) map[string]any {
	if c == nil {
		return nil
	}
	return c.byARN[arn]
}

// parameterNames lists the parameter names a control accepts.
func controlParameterNames(control map[string]any) []string {
	params, _ := control["Parameters"].([]any)
	names := []string{}
	for _, p := range params {
		names = append(names, p.(map[string]any)["Name"].(string))
	}
	return names
}

// deployableIn reports whether a control can be enabled from region: a GLOBAL
// control everywhere, a REGIONAL one only in its DeployableRegions.
func controlDeployableIn(control map[string]any, region string) bool {
	config := control["RegionConfiguration"].(map[string]any)
	if config["Scope"] == "GLOBAL" {
		return true
	}
	regions, _ := config["DeployableRegions"].([]any)
	return slices.Contains(regions, any(region))
}

var controlCatalog = &Service{
	Model: "controlcatalog", Title: "AWS Control Catalog", IAMPrefix: "controlcatalog", Issues: []int{195},
	Ops: []Op{
		{Name: "GetControl", Kind: Native, Handle: controlCatalogHandle},
		{Name: "ListControls", Kind: Native, Handle: controlCatalogHandle},
		{Name: "ListDomains", Kind: Native, Handle: controlCatalogListed},
		{Name: "ListObjectives", Kind: Native, Handle: controlCatalogListed},
		{Name: "ListCommonControls", Kind: Native, Handle: controlCatalogListed},
	},
	Bounds: []string{
		"AWS Control Catalog lists controls that AWS owns and no operation lets a caller author, so the simulator has none of its own: they come only from a JSON file the operator names with --controlcatalog-controls-file, and every control in it is operator-supplied synthetic data, not an AWS control definition. The file holds {\"controls\": [...]} whose elements have the official GetControl output shape, and optionally domains, objectives and commonControls whose elements have the official DomainSummary, ObjectiveSummary and CommonControlSummary shapes; it is validated whole at start-up against the pinned model (required members, enums, patterns, unknown members) and the documented rules (the global ARN form arn:aws:controlcatalog:::control/<id>, unique ARNs, DeployableRegions present for a REGIONAL control and absent for a GLOBAL one, unique parameter names), and an objective must name a domain of the file and a common control an objective of the file with that objective's domain, by Arn and Name. A bad file stops the start. Local limits: 1 MiB, 500 elements per list. Without the file, or without the list in it, a list operation returns an empty list, and GetControl answers ResourceNotFoundException.",
		"GetControl and ListControls are served in every Region from the same file. GetControl accepts the Control Catalog ARN form; the Control Tower form arn:aws:controltower:<region>::control/<id> answers ValidationException because the simulator holds no mapping between the two forms. ListControls filters by Implementations.Types and Implementations.Identifiers (both must match when both are given), lists controls ordered by ARN, uses 20 as the default page size (the simulator's choice; maxResults is 1 to 100) and binds a page token to the operation, Region and filter. IAM follows the service authorization reference operation list: GetControl checks controlcatalog:GetControl on the control ARN and controltower:DescribeGuardrail on *, ListControls checks controlcatalog:ListControls and controltower:ListGuardrails on *. ListDomains, ListObjectives (ObjectiveFilter.Domains) and ListCommonControls (CommonControlFilter.Objectives) answer the operator's lists the same way, ordered by ARN and filtered by at most one ARN (more answer ValidationException, as the reference says they are not supported); each checks its own action on *. ListControlMappings is not served (HTTP 501): the operator file holds no mapping between controls and frameworks or common controls.",
	},
}

// controlCatalogListed answers the operations of controlCatalogLists.
func controlCatalogListed(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	list := controlCatalogLists[slices.IndexFunc(controlCatalogLists, func(l controlCatalogList) bool { return l.op == q.op.Name })]
	wanted, _ := lookupPath(q.input, list.filter).([]any)
	if len(wanted) > 1 {
		return nil, Failure("ValidationException", list.filter+" accepts one ARN at a time.")
	}
	var above any
	if len(wanted) == 1 {
		above = wanted[0].(map[string]any)["Arn"]
	}
	items := []ctItem{}
	if catalog := q.e.cfg.ControlCatalog; catalog != nil {
		for i, entry := range catalog.lists[list.op] {
			if above == nil || lookupPath(entry, list.parent+".Arn") == above {
				items = append(items, ctItem{seq: int64(i + 1), value: entry})
			}
		}
	}
	out := map[string]any{}
	if err := q.ctPage(items, fmt.Sprint(above), list.output, "NextToken", "MaxResults", controlCatalogPageSize, false, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}

func controlCatalogHandle(q *request) (map[string]any, error) {
	catalog := q.e.cfg.ControlCatalog
	if q.op.Name == "GetControl" {
		arn, _ := q.input["ControlArn"].(string)
		if err := q.authorizeAction("controltower:DescribeGuardrail", "*"); err != nil {
			return nil, err
		}
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		if !controlCatalogARN.MatchString(arn) {
			return nil, Failure("ValidationException", "The simulator accepts only the Control Catalog ARN form arn:aws:controlcatalog:::control/<id>; it holds no mapping from Control Tower control identifiers.")
		}
		control := catalog.control(arn)
		if control == nil {
			return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The control " + arn + " is not in the operator's Control Catalog file."}
		}
		return q.ctOutput(control)
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("controltower:ListGuardrails", "*"); err != nil {
		return nil, err
	}
	types := spStrings(lookupPath(q.input, "Filter.Implementations.Types"))
	identifiers := spStrings(lookupPath(q.input, "Filter.Implementations.Identifiers"))
	scope := strings.Join(types, "\x00") + "\x01" + strings.Join(identifiers, "\x00")
	items := []ctItem{}
	if catalog != nil {
		for i, control := range catalog.controls {
			implementation, _ := control["Implementation"].(map[string]any)
			if len(types) > 0 && (implementation == nil || !slices.Contains(types, implementation["Type"].(string))) {
				continue
			}
			if len(identifiers) > 0 {
				identifier, _ := implementation["Identifier"].(string)
				if implementation == nil || !slices.Contains(identifiers, identifier) {
					continue
				}
			}
			items = append(items, ctItem{seq: int64(i + 1), value: control})
		}
	}
	out := map[string]any{}
	if err := q.ctPage(items, scope, "Controls", "NextToken", "MaxResults", controlCatalogPageSize, false, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}
