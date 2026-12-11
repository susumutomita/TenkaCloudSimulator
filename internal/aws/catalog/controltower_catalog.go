package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	controls []map[string]any // decoded GetControlResponse values, sorted by Arn
	byARN    map[string]map[string]any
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
// pinned model and the rules its documentation states.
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
	for key := range document {
		if key != "controls" {
			return nil, fmt.Errorf("Control Catalog file is not valid: member %q is not part of the file", key)
		}
	}
	raw, ok := document["controls"].([]any)
	if !ok {
		return nil, errors.New("Control Catalog file is not valid: controls must be a list")
	}
	if len(raw) > controlCatalogMaxControls {
		return nil, fmt.Errorf("Control Catalog file is not valid: at most %d controls", controlCatalogMaxControls)
	}
	model, err := loadModel("controlcatalog")
	if err != nil {
		return nil, err
	}
	catalog := &ControlCatalog{byARN: map[string]map[string]any{}}
	for i, item := range raw {
		at := fmt.Sprintf("controls[%d]", i)
		d := &decoder{model: model}
		value, err := d.decode(model.Operations["GetControl"].Output, item, at, 0)
		if err != nil {
			return nil, fmt.Errorf("Control Catalog file is not valid: %w", err)
		}
		control := value.(map[string]any)
		if err := controlCatalogRules(at, control); err != nil {
			return nil, fmt.Errorf("Control Catalog file is not valid: %w", err)
		}
		arn := control["Arn"].(string)
		if catalog.byARN[arn] != nil {
			return nil, fmt.Errorf("Control Catalog file is not valid: %s repeats the control %s", at, arn)
		}
		catalog.byARN[arn] = control
		catalog.controls = append(catalog.controls, control)
	}
	sort.Slice(catalog.controls, func(i, j int) bool {
		return catalog.controls[i]["Arn"].(string) < catalog.controls[j]["Arn"].(string)
	})
	return catalog, nil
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
	},
	Bounds: []string{
		"AWS Control Catalog lists controls that AWS owns and no operation lets a caller author, so the simulator has none of its own: they come only from a JSON file the operator names with --controlcatalog-controls-file, and every control in it is operator-supplied synthetic data, not an AWS control definition. The file holds {\"controls\": [...]} whose elements have the official GetControl output shape; it is validated whole at start-up against the pinned model (required members, enums, patterns, unknown members) and the documented rules (the global ARN form arn:aws:controlcatalog:::control/<id>, unique ARNs, DeployableRegions present for a REGIONAL control and absent for a GLOBAL one, unique parameter names). A bad file stops the start. Local limits: 1 MiB, 500 controls. Without the file ListControls returns an empty list and GetControl answers ResourceNotFoundException.",
		"GetControl and ListControls are served in every Region from the same file. GetControl accepts the Control Catalog ARN form; the Control Tower form arn:aws:controltower:<region>::control/<id> answers ValidationException because the simulator holds no mapping between the two forms. ListControls filters by Implementations.Types and Implementations.Identifiers (both must match when both are given), lists controls ordered by ARN, uses 20 as the default page size (the simulator's choice; maxResults is 1 to 100) and binds a page token to the operation, Region and filter. IAM follows the service authorization reference operation list: GetControl checks controlcatalog:GetControl on the control ARN and controltower:DescribeGuardrail on *, ListControls checks controlcatalog:ListControls and controltower:ListGuardrails on *. ListCommonControls, ListControlMappings, ListDomains and ListObjectives are not served (HTTP 501): their common controls, domains, objectives and framework mappings are AWS-owned data the operator file does not define.",
	},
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
