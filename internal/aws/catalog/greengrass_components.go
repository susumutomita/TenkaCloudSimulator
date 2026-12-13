package catalog

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// ggRecipe is a validated component recipe kept in both documented formats.
type ggRecipe struct {
	format, name, version  string
	description, publisher *string
	json, yaml             []byte
	platforms              []any
}

// The recipe reference allows major, minor and patch values up to 999999.
var ggSemver = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(?:-((?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

const ggRecipeFormatVersion = "2020-01-25"

// ggOutputBound limits the JSON form of a YAML recipe, so anchors and
// aliases cannot expand a 16 KB recipe without bound.
const ggOutputBound = 256 * 1024

func ggRecipeError(format string, args ...any) error {
	return invalid("Invalid component recipe: "+format, args...)
}

// ggParseRecipe validates an inline recipe and renders it in both formats.
// A recipe whose first non-blank character is { is JSON; anything else is
// one YAML document.
func ggParseRecipe(data []byte) (*ggRecipe, error) {
	if len(data) > ggRecipeBytes {
		return nil, ggRecipeError("the recipe exceeds the documented %d-byte (16 KB) quota.", ggRecipeBytes)
	}
	if !ggValidUTF8(data) {
		return nil, ggRecipeError("the recipe must be UTF-8 text without NUL characters.")
	}
	r := &ggRecipe{}
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '{' {
		r.format, r.json = "JSON", data
		decoder := json.NewDecoder(bytes.NewReader(data))
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, ggRecipeError("the JSON recipe does not parse: %v.", err)
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			return nil, ggRecipeError("the JSON recipe must hold exactly one object.")
		}
		node, err := ggYAMLNode(data)
		if err != nil {
			return nil, err
		}
		ggBlockStyle(node)
		var out bytes.Buffer
		encoder := yaml.NewEncoder(&out)
		encoder.SetIndent(2)
		if err := encoder.Encode(node); err != nil {
			return nil, ggRecipeError("the recipe cannot be written as YAML: %v.", err)
		}
		r.yaml = out.Bytes()
		// The YAML rendering must read back as the same recipe.
		back, err := ggYAMLToJSON(r.yaml)
		if err != nil || !ggSameJSON(back, data) {
			return nil, ggRecipeError("the recipe cannot be represented in YAML without changing it.")
		}
	} else {
		r.format, r.yaml = "YAML", data
		converted, err := ggYAMLToJSON(data)
		if err != nil {
			return nil, err
		}
		r.json = converted
	}
	value := map[string]any{}
	if err := ggDecode(string(r.json), &value); err != nil {
		return nil, ggRecipeError("the recipe must be an object.")
	}
	return r, r.check(value)
}

func ggYAMLNode(data []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := decoder.Decode(&node); err != nil {
		return nil, ggRecipeError("the recipe does not parse: %v.", strings.TrimSuffix(err.Error(), "."))
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, ggRecipeError("the recipe must be a single document.")
	}
	if len(node.Content) != 1 || node.Content[0].Kind != yaml.MappingNode {
		return nil, ggRecipeError("the recipe must be an object.")
	}
	return &node, nil
}

func ggBlockStyle(n *yaml.Node) {
	if n.Kind == yaml.MappingNode || n.Kind == yaml.SequenceNode {
		n.Style &^= yaml.FlowStyle
	}
	for _, child := range n.Content {
		ggBlockStyle(child)
	}
}

func ggSameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// ggYAMLToJSON writes a YAML recipe as JSON in document order. Only the
// core schema's string, integer, float, boolean, null and timestamp scalars
// are accepted; merge keys, binary and custom tags are refused.
func ggYAMLToJSON(data []byte) ([]byte, error) {
	node, err := ggYAMLNode(data)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := ggNodeJSON(node.Content[0], &out, 0); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func ggNodeJSON(n *yaml.Node, out *bytes.Buffer, depth int) error {
	if depth > 64 || out.Len() > ggOutputBound {
		return ggRecipeError("the recipe is nested too deeply or expands beyond %d bytes.", ggOutputBound)
	}
	write := func(v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return ggRecipeError("the value %q cannot be written as JSON.", n.Value)
		}
		out.Write(raw)
		return nil
	}
	switch n.Kind {
	case yaml.AliasNode:
		return ggNodeJSON(n.Alias, out, depth+1)
	case yaml.MappingNode:
		out.WriteByte('{')
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
				return ggRecipeError("every key must be a string; line %d is not (merge keys are not supported).", key.Line)
			}
			if seen[key.Value] {
				return ggRecipeError("the key %s is repeated on line %d.", key.Value, key.Line)
			}
			seen[key.Value] = true
			if i > 0 {
				out.WriteByte(',')
			}
			if err := write(key.Value); err != nil {
				return err
			}
			out.WriteByte(':')
			if err := ggNodeJSON(n.Content[i+1], out, depth+1); err != nil {
				return err
			}
		}
		out.WriteByte('}')
		return nil
	case yaml.SequenceNode:
		out.WriteByte('[')
		for i, item := range n.Content {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := ggNodeJSON(item, out, depth+1); err != nil {
				return err
			}
		}
		out.WriteByte(']')
		return nil
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!str", "!!timestamp":
			return write(n.Value)
		case "!!null":
			out.WriteString("null")
			return nil
		case "!!bool":
			var b bool
			if err := n.Decode(&b); err != nil {
				return ggRecipeError("line %d is not a boolean.", n.Line)
			}
			return write(b)
		case "!!int":
			var i int64
			if err := n.Decode(&i); err != nil {
				return ggRecipeError("the integer on line %d is out of range.", n.Line)
			}
			out.WriteString(strconv.FormatInt(i, 10))
			return nil
		case "!!float":
			var f float64
			if err := n.Decode(&f); err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
				return ggRecipeError("the number on line %d cannot be represented in JSON.", n.Line)
			}
			return write(f)
		}
	}
	return ggRecipeError("line %d uses the unsupported YAML tag %s.", n.Line, n.ShortTag())
}

// check applies the recipe format reference: RecipeFormatVersion
// 2020-01-25, a component name and a semantic version, and the documented
// platform value forms. Artifacts are refused because the simulator cannot
// fetch them.
func (r *ggRecipe) check(value map[string]any) error {
	if v, _ := value["RecipeFormatVersion"].(string); v != ggRecipeFormatVersion {
		return ggRecipeError("RecipeFormatVersion must be %s.", ggRecipeFormatVersion)
	}
	name, _ := value["ComponentName"].(string)
	if n := utf8.RuneCountInString(name); n < 1 || n > 128 {
		return ggRecipeError("ComponentName must be a string of 1 to 128 characters.")
	}
	if strings.Contains(name, ":") {
		return ggRecipeError("ComponentName cannot contain a colon; component ARNs separate their parts with colons.")
	}
	if err := ggText("ComponentName", name); err != nil {
		return err
	}
	version, _ := value["ComponentVersion"].(string)
	if len(version) > 64 || !ggSemver.MatchString(version) {
		return ggRecipeError("ComponentVersion must be a semantic version major.minor.patch with each value at most 999999.")
	}
	r.name, r.version = name, version
	for member, into := range map[string]**string{"ComponentDescription": &r.description, "ComponentPublisher": &r.publisher} {
		if raw, ok := value[member]; ok {
			text, isText := raw.(string)
			if !isText {
				return ggRecipeError("%s must be a string.", member)
			}
			*into = &text
		}
	}
	r.platforms = []any{}
	raw, ok := value["Manifests"]
	if !ok {
		return nil
	}
	manifests, isList := raw.([]any)
	if !isList {
		return ggRecipeError("Manifests must be a list.")
	}
	for i, item := range manifests {
		manifest, isMap := item.(map[string]any)
		if !isMap {
			return ggRecipeError("Manifests[%d] must be an object.", i)
		}
		if artifacts, present := manifest["Artifacts"]; present {
			if !isEmptyList(artifacts) {
				return ggRecipeError("Manifests[%d] declares Artifacts; the simulator cannot fetch or store component artifacts.", i)
			}
		}
		platform := map[string]any{"attributes": map[string]any{}}
		if n, present := manifest["Name"]; present {
			text, _ := n.(string)
			if text == "" {
				return ggRecipeError("Manifests[%d].Name must be a non-empty string.", i)
			}
			platform["name"] = text
		}
		if p, present := manifest["Platform"]; present {
			attributes, isMap := p.(map[string]any)
			if !isMap {
				return ggRecipeError("Manifests[%d].Platform must be an object.", i)
			}
			for key, v := range attributes {
				if err := ggPlatformValue(i, key, v); err != nil {
					return err
				}
			}
			platform["attributes"] = attributes
		}
		r.platforms = append(r.platforms, platform)
	}
	return nil
}

func isEmptyList(v any) bool {
	list, ok := v.([]any)
	return ok && len(list) == 0
}

// ggPlatformValue applies the recipe reference: an exact value starting
// with a letter or digit, * or a /regular expression/; runtime may only be
// aws_nucleus_lite or *.
func ggPlatformValue(i int, key string, v any) error {
	text, ok := v.(string)
	if key == "" || !ok || text == "" {
		return ggRecipeError("Manifests[%d].Platform values must be non-empty strings.", i)
	}
	if key == "runtime" && text != "aws_nucleus_lite" && text != "*" {
		return ggRecipeError("Manifests[%d].Platform.runtime must be aws_nucleus_lite or *.", i)
	}
	first, _ := utf8.DecodeRuneInString(text)
	exact := first < utf8.RuneSelf && (first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first >= '0' && first <= '9')
	regex := len(text) >= 2 && strings.HasPrefix(text, "/") && strings.HasSuffix(text, "/")
	if text != "*" && !exact && !regex {
		return ggRecipeError("Manifests[%d].Platform.%s must be an exact value starting with a letter or digit, * or a /regular expression/.", i, key)
	}
	return ggText("A platform value", text)
}

// ggSemverLess orders versions by semantic version precedence; build
// metadata does not change precedence, so equal versions fall back to text.
func ggSemverLess(a, b string) bool {
	if c := ggSemverCompare(a, b); c != 0 {
		return c < 0
	}
	return a < b
}

func ggSemverCompare(a, b string) int {
	ma, mb := ggSemver.FindStringSubmatch(a), ggSemver.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return strings.Compare(a, b)
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(ma[i])
		y, _ := strconv.Atoi(mb[i])
		if x != y {
			return ggSign(x - y)
		}
	}
	pa, pb := ma[4], mb[4]
	switch {
	case pa == pb:
		return 0
	case pa == "":
		return 1
	case pb == "":
		return -1
	}
	xs, ys := strings.Split(pa, "."), strings.Split(pb, ".")
	for i := 0; i < len(xs) && i < len(ys); i++ {
		x, xErr := strconv.ParseUint(xs[i], 10, 64)
		y, yErr := strconv.ParseUint(ys[i], 10, 64)
		switch {
		case xErr == nil && yErr == nil && x != y:
			if x < y {
				return -1
			}
			return 1
		case xErr == nil && yErr != nil:
			return -1
		case xErr != nil && yErr == nil:
			return 1
		case xErr != nil && yErr != nil && xs[i] != ys[i]:
			return strings.Compare(xs[i], ys[i])
		}
	}
	return ggSign(len(xs) - len(ys))
}

func ggSign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func ggTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func ggDeployable() map[string]any {
	return map[string]any{"componentState": "DEPLOYABLE", "errors": map[string]any{}}
}

// greengrassComponents serves the bound component operations.
func greengrassComponents(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateComponentVersion":
		out, err = q.ggCreateComponentVersion()
	case "DescribeComponent", "GetComponent":
		out, err = q.ggReadComponent()
	case "ListComponents":
		out, err = q.ggListComponents()
	case "ListComponentVersions":
		out, err = q.ggListComponentVersions()
	case "DeleteComponent":
		out, err = q.ggDeleteComponent()
	default:
		err = errors.New("unbound AWS IoT Greengrass component operation")
	}
	if err != nil {
		return nil, err
	}
	return q.ggProject(out)
}

func (q *request) ggCreateComponentVersion() (map[string]any, error) {
	if _, ok := q.input["lambdaFunction"]; ok {
		return nil, invalid("Creating a component from a Lambda function is not supported by the simulator; specify inlineRecipe.")
	}
	data, ok := q.input["inlineRecipe"].([]byte)
	if !ok {
		return nil, invalid("Specify inlineRecipe or lambdaFunction.")
	}
	recipe, err := ggParseRecipe(data)
	if err != nil {
		return nil, err
	}
	rawTags, _ := q.input["tags"].(map[string]any)
	tags, err := ggTags(rawTags)
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.ggComponentARN(recipe.name)); err != nil {
		return nil, err
	}
	// The service authorization reference lists greengrass:TagResource as an
	// action CreateComponentVersion authorizes; the tags go on the new version.
	if len(tags) > 0 {
		if err := q.authorizeAction("greengrass:TagResource", q.ggVersionARN(recipe.name, recipe.version)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.ggWrite(func(tx *sql.Tx) error {
		if cached, replay, err := q.ggReplay(tx); err != nil || replay {
			out = cached
			return err
		}
		var versions int
		err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_component_versions WHERE region=? AND name=?", q.region, recipe.name).Scan(&versions)
		if err != nil {
			return err
		}
		arn := q.ggVersionARN(recipe.name, recipe.version)
		var exists int
		err = tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_component_versions WHERE region=? AND name=? AND version=?", q.region, recipe.name, recipe.version).Scan(&exists)
		if err != nil {
			return err
		}
		if exists > 0 {
			return ggFault("conflict", ggResourceVersion, arn, "The component version %s %s already exists.", recipe.name, recipe.version)
		}
		if versions >= ggVersionQuota {
			return ggQuota("versions-per-component", "A component can have at most %d versions per Region.", ggVersionQuota)
		}
		var known int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_components WHERE region=? AND name=?", q.region, recipe.name).Scan(&known); err != nil {
			return err
		}
		if known == 0 {
			var components int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_components WHERE region=?", q.region).Scan(&components); err != nil {
				return err
			}
			if components >= ggComponentQuota {
				return ggQuota("components-per-region", "An account can have at most %d components per Region.", ggComponentQuota)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_gg_components VALUES(?,?,?,'{}')", q.region, recipe.name, seq); err != nil {
				return err
			}
		}
		now := q.now().UnixMilli()
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_gg_component_versions VALUES(?,?,?,?,?,?,?,?,?,?,?)", q.region, recipe.name, recipe.version, recipe.format,
			recipe.json, recipe.yaml, recipe.description, recipe.publisher, ggJSON(recipe.platforms), ggJSON(tags), now); err != nil {
			return err
		}
		out = map[string]any{"arn": arn, "componentName": recipe.name, "componentVersion": recipe.version,
			"creationTimestamp": ggTime(now), "status": ggDeployable()}
		return q.ggRemember(tx, out)
	})
	return out, err
}

type ggVersion struct {
	name, version, format, platforms, tags string
	json, yaml                             []byte
	description, publisher                 sql.NullString
	created                                int64
}

const ggVersionColumns = "name,version,format,recipe_json,recipe_yaml,description,publisher,platforms,tags,created_ms"

func ggScanVersion(s scanner) (ggVersion, error) {
	var v ggVersion
	err := s.Scan(&v.name, &v.version, &v.format, &v.json, &v.yaml, &v.description, &v.publisher, &v.platforms, &v.tags, &v.created)
	return v, err
}

// ggVersionTarget parses a component version ARN from the request.
func (q *request) ggVersionTarget() (ggTarget, string, error) {
	arn, _ := q.input["arn"].(string)
	t := q.ggParse(arn)
	if t.public {
		return t, arn, ggPublicRefused()
	}
	if t.kind != ggResourceVersion {
		return t, arn, invalid("arn must be a component version ARN.")
	}
	return t, arn, nil
}

func (q *request) ggReadVersion(db querier, t ggTarget, arn string) (ggVersion, error) {
	if !t.local {
		return ggVersion{}, ggFault("notfound", ggResourceVersion, arn, "The component version %s does not exist.", arn)
	}
	v, err := ggScanVersion(db.QueryRow("SELECT "+ggVersionColumns+" FROM aws_gg_component_versions WHERE region=? AND name=? AND version=?", q.region, t.name, t.version))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ggFault("notfound", ggResourceVersion, arn, "The component version %s does not exist.", arn)
	}
	return v, err
}

func (q *request) ggReadComponent() (map[string]any, error) {
	t, arn, err := q.ggVersionTarget()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	v, err := q.ggReadVersion(q.e.store.db, t, arn)
	if err != nil {
		return nil, err
	}
	tags, err := ggTagsOf(v.tags)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "GetComponent" {
		format, _ := q.input["recipeOutputFormat"].(string)
		if format == "" {
			format = v.format
		}
		recipe := v.json
		if format == "YAML" {
			recipe = v.yaml
		}
		return map[string]any{"recipeOutputFormat": format, "recipe": base64.StdEncoding.EncodeToString(recipe), "tags": tags}, nil
	}
	var platforms []any
	if err := ggDecode(v.platforms, &platforms); err != nil {
		return nil, err
	}
	out := map[string]any{"arn": arn, "componentName": v.name, "componentVersion": v.version,
		"creationTimestamp": ggTime(v.created), "status": ggDeployable(), "platforms": platforms, "tags": tags}
	if v.description.Valid {
		out["description"] = v.description.String
	}
	if v.publisher.Valid {
		out["publisher"] = v.publisher.String
	}
	return out, nil
}

// ggLatest returns the greatest version of one component.
func ggLatest(versions []ggVersion) ggVersion {
	latest := versions[0]
	for _, v := range versions[1:] {
		if ggSemverLess(latest.version, v.version) {
			latest = v
		}
	}
	return latest
}

func ggComponentVersions(db querier, region, name string) ([]ggVersion, error) {
	rows, err := db.Query("SELECT "+ggVersionColumns+" FROM aws_gg_component_versions WHERE region=? AND name=?", region, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ggVersion
	for rows.Next() {
		v, err := ggScanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (q *request) ggListComponents() (map[string]any, error) {
	if scope, _ := q.input["scope"].(string); scope == "PUBLIC" {
		return nil, ggPublicRefused()
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	after, err := q.ggAfter("PRIVATE")
	if err != nil {
		return nil, err
	}
	limit := q.ggPageSize()
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(q.ctx, "SELECT name,seq FROM aws_gg_components WHERE region=? AND seq>? ORDER BY seq LIMIT ?", q.region, after, limit+1)
	if err != nil {
		return nil, err
	}
	type entry struct {
		name string
		seq  int64
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.name, &e.seq); err != nil {
			rows.Close()
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(entries) > limit {
		entries = entries[:limit]
		out["nextToken"] = pageToken(q.op.Name, q.region, "PRIVATE", entries[limit-1].seq)
	}
	components := []any{}
	for _, e := range entries {
		versions, err := ggComponentVersions(tx, q.region, e.name)
		if err != nil {
			return nil, err
		}
		if len(versions) == 0 {
			return nil, errors.New("a stored component has no version")
		}
		latest := ggLatest(versions)
		var platforms []any
		if err := ggDecode(latest.platforms, &platforms); err != nil {
			return nil, err
		}
		summary := map[string]any{"arn": q.ggVersionARN(latest.name, latest.version), "componentVersion": latest.version,
			"creationTimestamp": ggTime(latest.created), "platforms": platforms}
		if latest.description.Valid && latest.description.String != "" {
			summary["description"] = latest.description.String
		}
		if latest.publisher.Valid && latest.publisher.String != "" {
			summary["publisher"] = latest.publisher.String
		}
		components = append(components, map[string]any{"arn": q.ggComponentARN(e.name), "componentName": e.name, "latestVersion": summary})
	}
	out["components"] = components
	return out, nil
}

func (q *request) ggListComponentVersions() (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	t := q.ggParse(arn)
	if t.public {
		return nil, ggPublicRefused()
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var versions []ggVersion
	var err error
	if t.local && t.kind == ggResourceComponent {
		versions, err = ggComponentVersions(q.e.store.db, q.region, t.name)
		if err != nil {
			return nil, err
		}
	}
	if len(versions) == 0 {
		return nil, ggFault("notfound", ggResourceComponent, arn, "The component %s does not exist.", arn)
	}
	// Greater versions are listed first, as the operation documents.
	slices.SortFunc(versions, func(a, b ggVersion) int {
		if ggSemverLess(a.version, b.version) {
			return 1
		}
		if ggSemverLess(b.version, a.version) {
			return -1
		}
		return 0
	})
	start, err := q.ggAfter(t.name)
	if err != nil {
		return nil, err
	}
	if start >= int64(len(versions)) && start > 0 {
		return nil, &fault{kind: "token", message: "The nextToken is not valid for this request."}
	}
	end := min(start+int64(q.ggPageSize()), int64(len(versions)))
	items := []any{}
	for _, v := range versions[start:end] {
		items = append(items, map[string]any{"componentName": v.name, "componentVersion": v.version, "arn": q.ggVersionARN(v.name, v.version)})
	}
	out := map[string]any{"componentVersions": items}
	if end < int64(len(versions)) {
		out["nextToken"] = pageToken(q.op.Name, q.region, t.name, end)
	}
	return out, nil
}

func (q *request) ggDeleteComponent() (map[string]any, error) {
	t, arn, err := q.ggVersionTarget()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err = q.ggWrite(func(tx *sql.Tx) error {
		if _, err := q.ggReadVersion(tx, t, arn); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_gg_component_versions WHERE region=? AND name=? AND version=?", q.region, t.name, t.version)); err != nil {
			return err
		}
		// A component exists while it has a version; its own tags go with it.
		_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_gg_components WHERE region=? AND name=? AND NOT EXISTS(SELECT 1 FROM aws_gg_component_versions WHERE region=? AND name=?)", q.region, t.name, q.region, t.name)
		return err
	})
	return map[string]any{}, err
}
