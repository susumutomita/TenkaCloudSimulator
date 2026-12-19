package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// AWS Cloud WAN core network policies. A policy document is parsed into the
// subset of "Core network policy version parameters in AWS Cloud WAN" (Cloud
// WAN user guide) that the simulator evaluates: the core network
// configuration with its edge locations and ASNs, segments with their edge
// locations, isolation, acceptance and filters, attachment policies that map
// attachments to segments, and the share and create-route segment actions.
// Every other section, parameter or value is refused, so a stored policy
// never carries a setting the simulator would ignore.

// The documented number of segments per core network (quotas page). The
// documented 1 MB policy size is not reached: the simulator accepts request
// bodies of at most 256 KiB.
const cwanMaxSegments = 40

var (
	cwanVersions     = []string{"2021.12", "2025.11", "2026.10"}
	cwanSegmentName  = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
	cwanRegionCode   = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	cwanASNRange     = regexp.MustCompile(`^([0-9]{1,10})-([0-9]{1,10})$`)
	cwanOperators    = []string{"equals", "not-equals", "contains", "begins-with"}
	cwanValueTypes   = []string{"resource-id", "region", "attachment-type", "account", "tag-value"}
	cwanAttachTypes  = []string{"vpc", "site-to-site-vpn", "connect", "transit-gateway-route-table"}
	cwanUnsupported  = []string{"network-function-groups", "attachment-routing-policy-rules", "routing-policies"}
	cwanASNIntervals = [][2]int64{{64512, 65534}, {4200000000, 4294967294}}
)

type cwanEdge struct {
	Location string
	ASN      int64
}

type cwanSegment struct {
	Name, Description       string
	EdgeLocations           []string // empty: every edge of the core network
	Isolate, RequireAccept  bool
	AllowFilter, DenyFilter []string
}

type cwanCondition struct {
	Type, Operator, Key, Value string
}

type cwanRule struct {
	Number            int
	Logic             string
	Conditions        []cwanCondition
	Method            string // constant or tag
	Segment, TagKey   string
	RequireAcceptance bool
}

type cwanAction struct {
	Action, Segment string
	// share
	ShareWith []string // expanded at evaluation; "*" means every segment
	Wildcard  bool
	Except    []string
	// create-route
	CIDRs        []string
	Destinations []string // attachment IDs
	Blackhole    bool
}

type cwanPolicy struct {
	Version            string
	Edges              []cwanEdge
	VPNECMP, DNS, SGRf bool
	Segments           []cwanSegment
	Rules              []cwanRule
	Actions            []cwanAction
}

// cwanPolicyError is one CoreNetworkPolicyError: ErrorCode, Message and Path.
// The error codes are the simulator's; AWS does not document its codes.
type cwanPolicyError struct{ Code, Message, Path string }

type cwanPolicyErrors []cwanPolicyError

func (e cwanPolicyErrors) Error() string {
	parts := make([]string, len(e))
	for i, item := range e {
		parts[i] = item.Path + ": " + item.Message
	}
	return strings.Join(parts, "; ")
}

func (e cwanPolicyErrors) fault() error {
	errs := make([]any, len(e))
	for i, item := range e {
		errs[i] = map[string]any{"ErrorCode": item.Code, "Message": item.Message, "Path": item.Path}
	}
	return &fault{kind: "validation", code: "CoreNetworkPolicyException", message: "The core network policy is not valid: " + e.Error(), fields: map[string]any{"Errors": errs}}
}

// cwanReader walks one decoded JSON object and records every problem with
// its path, so one refusal lists all of them.
type cwanReader struct{ errs cwanPolicyErrors }

func (r *cwanReader) fail(code, path, format string, args ...any) {
	r.errs = append(r.errs, cwanPolicyError{Code: code, Path: path, Message: fmt.Sprintf(format, args...)})
}

func (r *cwanReader) object(value any, path string, allowed ...string) map[string]any {
	object, ok := value.(map[string]any)
	if !ok {
		r.fail("INVALID_TYPE", path, "must be a JSON object")
		return nil
	}
	for key := range object {
		if !slices.Contains(allowed, key) {
			r.fail("UNSUPPORTED_PARAMETER", path+"."+key, "is not a parameter the simulator evaluates")
		}
	}
	return object
}

func (r *cwanReader) text(object map[string]any, key, path string, required bool) string {
	value, ok := object[key]
	if !ok {
		if required {
			r.fail("MISSING_PARAMETER", path+"."+key, "is required")
		}
		return ""
	}
	text, ok := value.(string)
	if !ok {
		r.fail("INVALID_TYPE", path+"."+key, "must be a string")
		return ""
	}
	if strings.ContainsFunc(text, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		r.fail("INVALID_VALUE", path+"."+key, "must not contain control characters")
		return ""
	}
	return text
}

func (r *cwanReader) boolean(object map[string]any, key, path string, fallback bool) bool {
	value, ok := object[key]
	if !ok {
		return fallback
	}
	flag, ok := value.(bool)
	if !ok {
		r.fail("INVALID_TYPE", path+"."+key, "must be true or false")
		return fallback
	}
	return flag
}

func (r *cwanReader) strings(object map[string]any, key, path string) []string {
	value, ok := object[key]
	if !ok {
		return nil
	}
	items, ok := value.([]any)
	if !ok {
		r.fail("INVALID_TYPE", path+"."+key, "must be an array of strings")
		return nil
	}
	out := []string{}
	for i, item := range items {
		text, ok := item.(string)
		if !ok {
			r.fail("INVALID_TYPE", fmt.Sprintf("%s.%s[%d]", path, key, i), "must be a string")
			continue
		}
		out = append(out, text)
	}
	return out
}

func (r *cwanReader) integer(object map[string]any, key, path string, low, high int64) (int64, bool) {
	value, ok := object[key]
	if !ok {
		return 0, false
	}
	number, isNumber := value.(json.Number)
	n, err := number.Int64()
	if !isNumber || err != nil || n < low || n > high {
		r.fail("INVALID_VALUE", path+"."+key, "must be an integer from %d to %d", low, high)
		return 0, false
	}
	return n, true
}

func (r *cwanReader) array(object map[string]any, key, path string, required bool) []any {
	value, ok := object[key]
	if !ok {
		if required {
			r.fail("MISSING_PARAMETER", path+"."+key, "is required")
		}
		return nil
	}
	items, ok := value.([]any)
	if !ok {
		r.fail("INVALID_TYPE", path+"."+key, "must be an array")
		return nil
	}
	return items
}

// cwanDecode reads exactly one JSON object with exact numbers.
func cwanDecode(document string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("text follows the JSON value")
	}
	return value, nil
}

// cwanParsePolicy validates a policy document and returns the evaluated
// subset, or the list of problems.
func cwanParsePolicy(document string) (*cwanPolicy, cwanPolicyErrors) {
	r := &cwanReader{}
	if bytes.HasPrefix([]byte(document), []byte("\xef\xbb\xbf")) {
		r.fail("CANNOT_PARSE", "$", "the document must not start with a byte-order mark")
		return nil, r.errs
	}
	value, err := cwanDecode(document)
	if err != nil {
		r.fail("CANNOT_PARSE", "$", "the document is not one JSON object: %v", err)
		return nil, r.errs
	}
	if object, ok := value.(map[string]any); ok {
		for _, section := range cwanUnsupported {
			if _, present := object[section]; present {
				r.fail("UNSUPPORTED_SECTION", "$."+section, "is not supported by the simulator")
				delete(object, section)
			}
		}
	}
	root := r.object(value, "$", "version", "core-network-configuration", "segments", "attachment-policies", "segment-actions")
	if root == nil {
		return nil, r.errs
	}
	p := &cwanPolicy{}
	p.Version = r.text(root, "version", "$", true)
	if p.Version != "" && !slices.Contains(cwanVersions, p.Version) {
		r.fail("INVALID_VALUE", "$.version", "must be one of %s", strings.Join(cwanVersions, ", "))
	}
	r.configuration(p, root)
	r.segments(p, root)
	r.rules(p, root)
	r.actions(p, root)
	if len(r.errs) > 0 {
		return nil, r.errs
	}
	return p, nil
}

func cwanASNInRanges(asn int64, ranges [][2]int64) bool {
	for _, span := range ranges {
		if asn >= span[0] && asn <= span[1] {
			return true
		}
	}
	return false
}

func (r *cwanReader) configuration(p *cwanPolicy, root map[string]any) {
	path := "$.core-network-configuration"
	value, ok := root["core-network-configuration"]
	if !ok {
		r.fail("MISSING_PARAMETER", path, "is required")
		return
	}
	config := r.object(value, path, "vpn-ecmp-support", "dns-support", "security-group-referencing-support", "asn-ranges", "edge-locations")
	if config == nil {
		return
	}
	p.VPNECMP = r.boolean(config, "vpn-ecmp-support", path, true)
	p.DNS = r.boolean(config, "dns-support", path, true)
	p.SGRf = r.boolean(config, "security-group-referencing-support", path, false)
	var ranges [][2]int64
	if _, present := config["asn-ranges"]; !present {
		r.fail("MISSING_PARAMETER", path+".asn-ranges", "is required")
	}
	for i, text := range r.strings(config, "asn-ranges", path) {
		var low, high int64
		var err1, err2 error = errors.New("no range"), nil
		if match := cwanASNRange.FindStringSubmatch(text); match != nil {
			low, err1 = strconv.ParseInt(match[1], 10, 64)
			high, err2 = strconv.ParseInt(match[2], 10, 64)
		}
		if err1 != nil || err2 != nil || low > high || !slices.ContainsFunc(cwanASNIntervals, func(span [2]int64) bool { return low >= span[0] && high <= span[1] }) {
			r.fail("INVALID_VALUE", fmt.Sprintf("%s.asn-ranges[%d]", path, i), "must be a range from-to inside 64512-65534 or 4200000000-4294967294")
			continue
		}
		ranges = append(ranges, [2]int64{low, high})
	}
	items := r.array(config, "edge-locations", path, true)
	if items != nil && len(items) == 0 {
		r.fail("MISSING_PARAMETER", path+".edge-locations", "needs at least one edge location")
	}
	used := map[int64]bool{}
	seen := map[string]bool{}
	var pending []int
	for i, item := range items {
		at := fmt.Sprintf("%s.edge-locations[%d]", path, i)
		edge := r.object(item, at, "location", "asn")
		if edge == nil {
			continue
		}
		location := r.text(edge, "location", at, true)
		if location != "" && !cwanRegionCode.MatchString(location) {
			r.fail("INVALID_VALUE", at+".location", "must be an AWS Region code such as us-east-1")
		}
		if seen[location] {
			r.fail("DUPLICATE_EDGE_LOCATION", at+".location", "%s is listed twice; a core network has one edge per Region", location)
		}
		seen[location] = true
		asn, given := r.integer(edge, "asn", at, 1, 4294967294)
		if given {
			if !cwanASNInRanges(asn, ranges) {
				r.fail("INVALID_VALUE", at+".asn", "must be inside asn-ranges")
			} else if used[asn] {
				r.fail("DUPLICATE_ASN", at+".asn", "%d is used by another edge location", asn)
			}
			used[asn] = true
		} else {
			pending = append(pending, len(p.Edges))
		}
		p.Edges = append(p.Edges, cwanEdge{Location: location, ASN: asn})
	}
	// An edge without an ASN takes the lowest free ASN of asn-ranges, in the
	// order the edge locations are listed.
	for _, index := range pending {
		assigned := false
		for _, span := range ranges {
			for asn := span[0]; asn <= span[1] && !assigned; asn++ {
				if !used[asn] {
					used[asn], p.Edges[index].ASN, assigned = true, asn, true
				}
			}
		}
		if !assigned && len(ranges) > 0 {
			r.fail("ASN_RANGE_EXHAUSTED", path+".asn-ranges", "has no free ASN for edge location %s", p.Edges[index].Location)
		}
	}
}

func (p *cwanPolicy) edgeNames() []string {
	names := make([]string, len(p.Edges))
	for i, edge := range p.Edges {
		names[i] = edge.Location
	}
	return names
}

func (p *cwanPolicy) segment(name string) *cwanSegment {
	for i := range p.Segments {
		if p.Segments[i].Name == name {
			return &p.Segments[i]
		}
	}
	return nil
}

// segmentEdges are the edge locations a segment runs on.
func (p *cwanPolicy) segmentEdges(s *cwanSegment) []string {
	if len(s.EdgeLocations) > 0 {
		return s.EdgeLocations
	}
	return p.edgeNames()
}

func (r *cwanReader) segments(p *cwanPolicy, root map[string]any) {
	items := r.array(root, "segments", "$", true)
	if items != nil && len(items) == 0 {
		r.fail("MISSING_PARAMETER", "$.segments", "needs at least one segment")
	}
	if len(items) > cwanMaxSegments {
		r.fail("TOO_MANY_SEGMENTS", "$.segments", "a core network has at most %d segments", cwanMaxSegments)
	}
	edges := p.edgeNames()
	for i, item := range items {
		at := fmt.Sprintf("$.segments[%d]", i)
		object := r.object(item, at, "name", "description", "edge-locations", "isolate-attachments", "require-attachment-acceptance", "deny-filter", "allow-filter")
		if object == nil {
			continue
		}
		s := cwanSegment{Name: r.text(object, "name", at, true), Description: r.text(object, "description", at, false)}
		if s.Name != "" && !cwanSegmentName.MatchString(s.Name) {
			r.fail("INVALID_VALUE", at+".name", "valid characters are a-z, A-Z and 0-9")
		}
		if p.segment(s.Name) != nil {
			r.fail("DUPLICATE_SEGMENT", at+".name", "segment %s is defined twice", s.Name)
		}
		s.EdgeLocations = r.strings(object, "edge-locations", at)
		for _, location := range s.EdgeLocations {
			if !slices.Contains(edges, location) {
				r.fail("INVALID_VALUE", at+".edge-locations", "%s is not an edge location of core-network-configuration", location)
			}
		}
		s.Isolate = r.boolean(object, "isolate-attachments", at, false)
		s.RequireAccept = r.boolean(object, "require-attachment-acceptance", at, true)
		s.AllowFilter = r.strings(object, "allow-filter", at)
		s.DenyFilter = r.strings(object, "deny-filter", at)
		if _, allow := object["allow-filter"]; allow {
			if _, deny := object["deny-filter"]; deny {
				r.fail("CONFLICTING_PARAMETERS", at, "allow-filter and deny-filter cannot be used together")
			}
		}
		p.Segments = append(p.Segments, s)
	}
	for i, s := range p.Segments {
		for _, name := range slices.Concat(s.AllowFilter, s.DenyFilter) {
			if p.segment(name) == nil {
				r.fail("UNKNOWN_SEGMENT", fmt.Sprintf("$.segments[%d]", i), "filter names segment %s, which is not defined", name)
			}
		}
	}
}

func (r *cwanReader) rules(p *cwanPolicy, root map[string]any) {
	numbers := map[int]bool{}
	for i, item := range r.array(root, "attachment-policies", "$", false) {
		at := fmt.Sprintf("$.attachment-policies[%d]", i)
		object := r.object(item, at, "rule-number", "description", "condition-logic", "conditions", "action")
		if object == nil {
			continue
		}
		var rule cwanRule
		number, ok := r.integer(object, "rule-number", at, 1, 65535)
		if !ok {
			if _, present := object["rule-number"]; !present {
				r.fail("MISSING_PARAMETER", at+".rule-number", "is required")
			}
		}
		rule.Number = int(number)
		if numbers[rule.Number] {
			r.fail("DUPLICATE_RULE_NUMBER", at+".rule-number", "rule number %d is used twice", rule.Number)
		}
		numbers[rule.Number] = true
		r.text(object, "description", at, false)
		rule.Logic = r.text(object, "condition-logic", at, false)
		if rule.Logic != "" && rule.Logic != "and" && rule.Logic != "or" {
			r.fail("INVALID_VALUE", at+".condition-logic", "must be and or or")
		}
		conditions := r.array(object, "conditions", at, true)
		if conditions != nil && len(conditions) == 0 {
			r.fail("MISSING_PARAMETER", at+".conditions", "needs at least one condition")
		}
		if len(conditions) > 1 && rule.Logic == "" {
			r.fail("MISSING_PARAMETER", at+".condition-logic", "is required with more than one condition")
		}
		for j, raw := range conditions {
			cat := fmt.Sprintf("%s.conditions[%d]", at, j)
			c := r.object(raw, cat, "type", "operator", "key", "value")
			if c == nil {
				continue
			}
			cond := cwanCondition{Type: r.text(c, "type", cat, true), Operator: r.text(c, "operator", cat, false), Key: r.text(c, "key", cat, false), Value: r.text(c, "value", cat, false)}
			switch {
			case cond.Type == "any":
				if len(c) != 1 {
					r.fail("UNSUPPORTED_PARAMETER", cat, "an any condition takes no other parameter")
				}
			case cond.Type == "tag-exists":
				if cond.Key == "" || cond.Operator != "" || cond.Value != "" {
					r.fail("INVALID_VALUE", cat, "a tag-exists condition takes only key")
				}
			case slices.Contains(cwanValueTypes, cond.Type):
				if !slices.Contains(cwanOperators, cond.Operator) {
					r.fail("INVALID_VALUE", cat+".operator", "must be one of %s", strings.Join(cwanOperators, ", "))
				}
				if _, has := c["value"]; !has {
					r.fail("MISSING_PARAMETER", cat+".value", "is required")
				}
				if (cond.Type == "tag-value") != (cond.Key != "") {
					r.fail("INVALID_VALUE", cat+".key", "key is required for tag-value and not used by the other condition types")
				}
				if cond.Type == "attachment-type" && !slices.Contains(cwanAttachTypes, cond.Value) {
					r.fail("INVALID_VALUE", cat+".value", "must be one of %s", strings.Join(cwanAttachTypes, ", "))
				}
			case cond.Type != "":
				r.fail("INVALID_VALUE", cat+".type", "must be any, resource-id, region, attachment-type, account, tag-value or tag-exists")
			}
			rule.Conditions = append(rule.Conditions, cond)
		}
		action := r.object(object["action"], at+".action", "association-method", "segment", "tag-value-of-key", "require-acceptance")
		if action != nil {
			rule.Method = r.text(action, "association-method", at+".action", true)
			switch rule.Method {
			case "constant":
				rule.Segment = r.text(action, "segment", at+".action", true)
				if rule.Segment != "" && p.segment(rule.Segment) == nil {
					r.fail("UNKNOWN_SEGMENT", at+".action.segment", "segment %s is not defined", rule.Segment)
				}
				if _, has := action["tag-value-of-key"]; has {
					r.fail("UNSUPPORTED_PARAMETER", at+".action.tag-value-of-key", "is used only with association-method tag")
				}
			case "tag":
				rule.TagKey = r.text(action, "tag-value-of-key", at+".action", true)
				if _, has := action["segment"]; has {
					r.fail("UNSUPPORTED_PARAMETER", at+".action.segment", "is used only with association-method constant")
				}
			case "":
			default:
				r.fail("INVALID_VALUE", at+".action.association-method", "must be constant or tag")
			}
			rule.RequireAcceptance = r.boolean(action, "require-acceptance", at+".action", false)
		}
		p.Rules = append(p.Rules, rule)
	}
	sort.SliceStable(p.Rules, func(i, j int) bool { return p.Rules[i].Number < p.Rules[j].Number })
}

func (r *cwanReader) actions(p *cwanPolicy, root map[string]any) {
	for i, item := range r.array(root, "segment-actions", "$", false) {
		at := fmt.Sprintf("$.segment-actions[%d]", i)
		object, _ := item.(map[string]any)
		kind := ""
		if object != nil {
			kind, _ = object["action"].(string)
		}
		var a cwanAction
		switch kind {
		case "share":
			object = r.object(item, at, "action", "mode", "segment", "share-with")
		case "create-route":
			object = r.object(item, at, "action", "segment", "destination-cidr-blocks", "destinations", "description")
		default:
			r.object(item, at, "action")
			r.fail("UNSUPPORTED_ACTION", at+".action", "only share and create-route actions are evaluated by the simulator")
			continue
		}
		if object == nil {
			continue
		}
		a.Action = kind
		a.Segment = r.text(object, "segment", at, true)
		if a.Segment != "" && p.segment(a.Segment) == nil {
			r.fail("UNKNOWN_SEGMENT", at+".segment", "segment %s is not defined", a.Segment)
		}
		if kind == "share" {
			if mode := r.text(object, "mode", at, true); mode != "" && mode != "attachment-route" {
				r.fail("INVALID_VALUE", at+".mode", "attachment-route is the only supported value")
			}
			switch with := object["share-with"].(type) {
			case string:
				if with != "*" {
					r.fail("INVALID_VALUE", at+".share-with", "must be an array of segments, \"*\" or an object with except")
				}
				a.Wildcard = true
			case []any:
				a.ShareWith = r.strings(object, "share-with", at)
			case map[string]any:
				except := r.object(with, at+".share-with", "except")
				a.Wildcard = true
				a.Except = r.strings(except, "except", at+".share-with")
			case nil:
				r.fail("MISSING_PARAMETER", at+".share-with", "is required")
			default:
				r.fail("INVALID_TYPE", at+".share-with", "must be an array of segments, \"*\" or an object with except")
			}
			for _, name := range slices.Concat(a.ShareWith, a.Except) {
				if p.segment(name) == nil {
					r.fail("UNKNOWN_SEGMENT", at+".share-with", "segment %s is not defined", name)
				}
			}
		} else {
			r.text(object, "description", at, false)
			a.CIDRs = r.strings(object, "destination-cidr-blocks", at)
			if len(a.CIDRs) == 0 {
				r.fail("MISSING_PARAMETER", at+".destination-cidr-blocks", "needs at least one CIDR block")
			}
			for j, cidr := range a.CIDRs {
				prefix, err := netip.ParsePrefix(cidr)
				if err != nil || prefix.Masked() != prefix {
					r.fail("INVALID_VALUE", fmt.Sprintf("%s.destination-cidr-blocks[%d]", at, j), "%q is not a CIDR block", cidr)
				}
			}
			switch to := object["destinations"].(type) {
			case string:
				if to != "blackhole" {
					r.fail("INVALID_VALUE", at+".destinations", "must be an array of attachment IDs or blackhole")
				}
				a.Blackhole = true
			case []any:
				a.Destinations = r.strings(object, "destinations", at)
				if len(a.Destinations) == 0 {
					r.fail("MISSING_PARAMETER", at+".destinations", "needs at least one attachment ID")
				}
				for _, id := range a.Destinations {
					if !cwanAttachmentID.MatchString(id) {
						r.fail("INVALID_VALUE", at+".destinations", "%q is not an attachment ID", id)
					}
				}
			case nil:
				r.fail("MISSING_PARAMETER", at+".destinations", "is required")
			default:
				r.fail("INVALID_TYPE", at+".destinations", "must be an array of attachment IDs or blackhole")
			}
		}
		p.Actions = append(p.Actions, a)
	}
}

// ----- attachment mapping -----

// cwanAttachmentFacts are the attributes attachment-policies conditions read.
type cwanAttachmentFacts struct {
	ResourceID, Region, Account string
	Tags                        map[string]string
}

func cwanCompare(operator, have, want string) bool {
	switch operator {
	case "equals":
		return have == want
	case "not-equals":
		return have != want
	case "contains":
		return strings.Contains(have, want)
	default: // begins-with
		return strings.HasPrefix(have, want)
	}
}

func (c cwanCondition) matches(f cwanAttachmentFacts) bool {
	switch c.Type {
	case "any":
		return true
	case "tag-exists":
		_, ok := f.Tags[c.Key]
		return ok
	case "tag-value":
		value, ok := f.Tags[c.Key]
		return ok && cwanCompare(c.Operator, value, c.Value)
	case "resource-id":
		return cwanCompare(c.Operator, f.ResourceID, c.Value)
	case "region":
		return cwanCompare(c.Operator, f.Region, c.Value)
	case "attachment-type":
		return cwanCompare(c.Operator, "vpc", c.Value)
	default: // account
		return cwanCompare(c.Operator, f.Account, c.Value)
	}
}

func (rule cwanRule) matches(f cwanAttachmentFacts) bool {
	if rule.Logic == "or" {
		return slices.ContainsFunc(rule.Conditions, func(c cwanCondition) bool { return c.matches(f) })
	}
	for _, c := range rule.Conditions {
		if !c.matches(f) {
			return false
		}
	}
	return true
}

// cwanMapping is the result of attachment-policies for one attachment.
type cwanMapping struct {
	Segment          string
	Rule             int
	RequireAccepting bool
}

// mapAttachment applies the rules from the lowest number; the first match
// decides. A tag association whose tag value names no segment, or a segment
// that does not run at the attachment's edge location, leaves the
// attachment without a segment, as the guide says for a rule that matches
// nothing.
func (p *cwanPolicy) mapAttachment(f cwanAttachmentFacts) cwanMapping {
	for _, rule := range p.Rules {
		if !rule.matches(f) {
			continue
		}
		name := rule.Segment
		if rule.Method == "tag" {
			name = f.Tags[rule.TagKey]
		}
		s := p.segment(name)
		if s == nil || !slices.Contains(p.segmentEdges(s), f.Region) {
			return cwanMapping{}
		}
		return cwanMapping{Segment: s.Name, Rule: rule.Number, RequireAccepting: s.RequireAccept || rule.RequireAcceptance}
	}
	return cwanMapping{}
}

// ----- sharing -----

// shares returns, for each segment, the segments whose attachment routes it
// receives through share actions, after its allow-filter or deny-filter.
func (p *cwanPolicy) shares() map[string][]string {
	out := map[string][]string{}
	add := func(to, from string) {
		if to == from || slices.Contains(out[to], from) {
			return
		}
		s := p.segment(to)
		if slices.Contains(s.DenyFilter, from) || len(s.AllowFilter) > 0 && !slices.Contains(s.AllowFilter, from) {
			return
		}
		out[to] = append(out[to], from)
	}
	for _, a := range p.Actions {
		if a.Action != "share" {
			continue
		}
		with := a.ShareWith
		if a.Wildcard {
			with = nil
			for _, s := range p.Segments {
				if !slices.Contains(a.Except, s.Name) {
					with = append(with, s.Name)
				}
			}
		}
		for _, other := range with {
			add(a.Segment, other)
			add(other, a.Segment)
		}
	}
	for name := range out {
		sort.Strings(out[name])
	}
	return out
}
