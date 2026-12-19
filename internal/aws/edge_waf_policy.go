package aws

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This offline catalog describes control-plane identifiers and capacities only.
// AWS WAF Developer Guide snapshot, 2026-12-17. Each static pin has a release
// in the changelog. Regional availability and expiration are outside its scope.
// https://docs.aws.amazon.com/waf/latest/developerguide/aws-managed-rule-groups-changelog.html
// https://docs.aws.amazon.com/waf/latest/developerguide/aws-managed-rule-groups-baseline.html
// https://docs.aws.amazon.com/waf/latest/developerguide/aws-managed-rule-groups-ip-rep.html
// https://docs.aws.amazon.com/waf/latest/developerguide/aws-managed-rule-groups-use-case.html
type edgeManagedGroup struct {
	capacity int
	// Empty key is the unpinned catalog. An explicit empty Version is invalid.
	rules map[string][]string
}

func edgeGroup(capacity int, names string, versions ...string) edgeManagedGroup {
	rules := map[string][]string{"": strings.Fields(names)}
	for _, version := range versions {
		rules["Version_"+version] = rules[""]
	}
	return edgeManagedGroup{capacity, rules}
}

const (
	edgeKnown126 = "JavaDeserializationRCE_HEADER JavaDeserializationRCE_BODY JavaDeserializationRCE_URIPATH JavaDeserializationRCE_QUERYSTRING " +
		"Host_localhost_HEADER PROPFIND_METHOD ExploitablePaths_URIPATH Log4JRCE_HEADER Log4JRCE_QUERYSTRING Log4JRCE_BODY Log4JRCE_URIPATH ReactJSRCE_BODY"
	edgeKnown127 = edgeKnown126 + " ApacheMod_HTTP2"
	edgeKnown128 = edgeKnown127 + " Java4Shell_BODY Java4Shell_QUERYARGUMENTS Java4Shell_HEADER"
	edgeKnown129 = edgeKnown128 + " Java4Shell_AUTHORIZATION_HEADER Ruby2Shell_METHODOVERRIDE_HEADER Ruby2Shell_MethodOverride_BODY Ruby2Shell_MULTIPARTMETHOD"
	edgeSQL13    = "SQLi_QUERYARGUMENTS SQLiExtendedPatterns_QUERYARGUMENTS SQLi_BODY SQLiExtendedPatterns_BODY SQLi_COOKIE SQLi_URIPATH"
	edgeSQL23    = edgeSQL13 + " SQLiExtendedPatterns_HEADER SQLiExtendedPatterns_URIPATH"
)

var edgeManagedCatalog = map[string]edgeManagedGroup{
	"AWSManagedRulesCommonRuleSet": edgeGroup(700,
		"NoUserAgent_HEADER UserAgent_BadBots_HEADER SizeRestrictions_QUERYSTRING SizeRestrictions_Cookie_HEADER SizeRestrictions_BODY SizeRestrictions_URIPATH "+
			"EC2MetaDataSSRF_BODY EC2MetaDataSSRF_COOKIE EC2MetaDataSSRF_URIPATH EC2MetaDataSSRF_QUERYARGUMENTS "+
			"GenericLFI_QUERYARGUMENTS GenericLFI_URIPATH GenericLFI_BODY RestrictedExtensions_URIPATH RestrictedExtensions_QUERYARGUMENTS "+
			"GenericRFI_QUERYARGUMENTS GenericRFI_BODY GenericRFI_URIPATH CrossSiteScripting_COOKIE CrossSiteScripting_QUERYARGUMENTS "+
			"CrossSiteScripting_BODY CrossSiteScripting_URIPATH",
		"1.16", "1.17", "1.18", "1.19", "1.20", "1.21", "1.22", "1.23"),
	"AWSManagedRulesKnownBadInputsRuleSet": {200, map[string][]string{
		"":             strings.Fields(edgeKnown129),
		"Version_1.24": strings.Fields(edgeKnown126), "Version_1.25": strings.Fields(edgeKnown126), "Version_1.26": strings.Fields(edgeKnown126),
		"Version_1.27": strings.Fields(edgeKnown127), "Version_1.28": strings.Fields(edgeKnown128), "Version_1.29": strings.Fields(edgeKnown129),
	}},
	"AWSManagedRulesSQLiRuleSet": {200, map[string][]string{
		"": strings.Fields(edgeSQL23), "Version_1.3": strings.Fields(edgeSQL13),
		// AWS documents the separate 2.0 lineage but no matching override inventory.
		"Version_2.0": nil, "Version_2.3": strings.Fields(edgeSQL23), "Version_2.4": strings.Fields(edgeSQL23), "Version_2.5": strings.Fields(edgeSQL23),
	}},
	"AWSManagedRulesAmazonIpReputationList": edgeGroup(25, "AWSManagedIPReputationList AWSManagedReconnaissanceList AWSManagedIPDDoSList"),
	"AWSManagedRulesAnonymousIpList":        edgeGroup(50, "AnonymousIPList HostingProviderIPList"),
	"AWSManagedRulesAdminProtectionRuleSet": edgeGroup(100, "AdminProtection_URIPATH"),
	"AWSManagedRulesLinuxRuleSet":           edgeGroup(200, "LFI_URIPATH LFI_QUERYSTRING LFI_HEADER", "2.5", "2.6"),
	"AWSManagedRulesUnixRuleSet":            edgeGroup(100, "UNIXShellCommandsVariables_QUERYSTRING UNIXShellCommandsVariables_BODY UNIXShellCommandsVariables_HEADER", "3.0", "3.1", "3.2", "3.3"),
	"AWSManagedRulesWordPressRuleSet":       edgeGroup(100, "WordPressExploitableCommands_QUERYSTRING WordPressExploitablePaths_URIPATH", "1.3"),
	"AWSManagedRulesPHPRuleSet": edgeGroup(100, "PHPHighRiskMethodsVariables_HEADER PHPHighRiskMethodsVariables_QUERYSTRING PHPHighRiskMethodsVariables_BODY "+
		"PHPHighRiskMethodsVariables_URIPATH PHP2Shell_BODY PHP2Shell_BODY_Extended PHPUploadProgressSerializedObject_BODY PHPFPMSmuggling_BODY", "2.6"),
	"AWSManagedRulesWindowsRuleSet": edgeGroup(200, "WindowsShellCommands_HEADER WindowsShellCommands_QUERYARGUMENTS WindowsShellCommands_QUERYSTRING "+
		"WindowsShellCommands_URIPATH WindowsShellCommands_BODY PowerShellCommands_COOKIE PowerShellCommands_QUERYARGUMENTS PowerShellCommands_BODY "+
		"ASPNetDynamicCompilationRCE_URIPATH IISStaleQueryPointerAuthBypass IIS2Bleed_URIPATH IIS2Bleed_Range_HEADER", "2.8"),
}

var (
	edgeWAFDescription = regexp.MustCompile("^[A-Za-z0-9=:#@/,.-][A-Za-z0-9+=:#@/,. \\t\\r\\n-]+[A-Za-z0-9+=:#@/,.-]$")
	edgeWAFTag         = regexp.MustCompile("^[\\p{L}\\p{N}\\p{Z}_.:/=+@-]*$")
)

func edgeWAFOnly(m map[string]any, fields ...string) bool {
	if m == nil || len(m) > len(fields) {
		return false
	}
	for k := range m {
		if !slices.Contains(fields, k) {
			return false
		}
	}
	return true
}

// taggedYAML retains integer spelling. JSON callers use Decoder.UseNumber.
func edgeWAFNumber(value any) (int, bool) {
	var raw string
	switch n := value.(type) {
	case string:
		raw = n
	case json.Number:
		raw = n.String()
	default:
		return 0, false
	}
	n, err := strconv.ParseUint(raw, 10, 31)
	return int(n), err == nil && strconv.FormatUint(n, 10) == raw
}

func edgeWAFAction(value any, allowed ...string) bool {
	action, _ := value.(map[string]any)
	if len(action) != 1 {
		return false
	}
	for _, key := range allowed {
		if opts, ok := action[key].(map[string]any); ok && opts != nil && len(opts) == 0 {
			return true
		}
	}
	return false
}

func edgeWAFVisible(value any) bool {
	v, _ := value.(map[string]any)
	_, metrics := v["CloudWatchMetricsEnabled"].(bool)
	_, sampling := v["SampledRequestsEnabled"].(bool)
	return len(v) == 3 && metrics && sampling && wafVisibility(WAFVisibility{MetricName: stringValue(v["MetricName"])}) == nil
}

func edgeWAFTags(value any) bool {
	tags, _ := value.([]any)
	if len(tags) == 0 || len(tags) > 50 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key := stringValue(tag["Key"])
		val, ok := tag["Value"].(string)
		if len(tag) != 2 || !ok || key == "" || utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(val) > 256 ||
			!edgeWAFTag.MatchString(key) || !edgeWAFTag.MatchString(val) || strings.HasPrefix(strings.ToLower(key), "aws:") || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

// https://docs.aws.amazon.com/waf/latest/APIReference/API_DataProtectionConfig.html
// https://docs.aws.amazon.com/waf/latest/APIReference/API_FieldToProtect.html
func edgeWAFProtection(value any) bool {
	config, _ := value.(map[string]any)
	protections, _ := config["DataProtections"].([]any)
	if len(config) != 1 || len(protections) < 1 || len(protections) > 26 {
		return false
	}
	seen := map[[2]string]bool{}
	for _, item := range protections {
		p, _ := item.(map[string]any)
		field, _ := p["Field"].(map[string]any)
		kind := stringValue(field["FieldType"])
		keys, _ := field["FieldKeys"].([]any)
		if len(p) != 2 || p["Action"] != "SUBSTITUTION" || len(field) != 2 ||
			(kind != "SINGLE_HEADER" && kind != "SINGLE_QUERY_ARGUMENT") || len(keys) < 1 || len(keys) > 100 {
			return false
		}
		for _, key := range keys {
			name := stringValue(key)
			if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 64 || strings.TrimSpace(name) == "" ||
				kind == "SINGLE_HEADER" && !routedWAFHeader.MatchString(name) {
				return false
			}
			id := [2]string{kind, strings.ToLower(name)}
			if seen[id] {
				return false
			}
			seen[id] = true
		}
	}
	return true
}

func edgeWAFManaged(m map[string]any) (int, bool) {
	group, known := edgeManagedCatalog[stringValue(m["Name"])]
	if !known || !edgeWAFOnly(m, "Name", "VendorName", "Version", "RuleActionOverrides") || m["VendorName"] != "AWS" {
		return 0, false
	}
	version := stringValue(m["Version"])
	if _, pinned := m["Version"]; pinned && version == "" {
		return 0, false
	}
	names, ok := group.rules[version]
	if !ok {
		return 0, false
	}
	if raw, supplied := m["RuleActionOverrides"]; supplied {
		overrides, _ := raw.([]any)
		if len(overrides) < 1 || len(overrides) > 100 {
			return 0, false
		}
		seen := map[string]bool{}
		for _, item := range overrides {
			override, _ := item.(map[string]any)
			name := stringValue(override["Name"])
			if len(override) != 2 || seen[name] || !slices.Contains(names, name) || !edgeWAFAction(override["ActionToUse"], "Count") {
				return 0, false
			}
			seen[name] = true
		}
	}
	return group.capacity, true
}

// The supported statements use the documented base rate plus 30 WCUs per
// custom key. Scope-down statements would require separate capacity accounting.
// https://docs.aws.amazon.com/waf/latest/developerguide/waf-rule-statement-type-rate-based.html
func edgeWAFRate(m map[string]any) (int, bool) {
	limit, ok := edgeWAFNumber(m["Limit"])
	if !edgeWAFOnly(m, "Limit", "AggregateKeyType", "EvaluationWindowSec", "CustomKeys") || !ok || limit < 10 || limit > 2_000_000_000 {
		return 0, false
	}
	if v, supplied := m["EvaluationWindowSec"]; supplied {
		window, ok := edgeWAFNumber(v)
		if !ok || !slices.Contains([]int{60, 120, 300, 600}, window) {
			return 0, false
		}
	}
	if m["AggregateKeyType"] == "IP" {
		_, hasKeys := m["CustomKeys"]
		return 2, !hasKeys
	}
	keys, _ := m["CustomKeys"].([]any)
	if m["AggregateKeyType"] != "CUSTOM_KEYS" || len(keys) < 2 || len(keys) > 5 {
		return 0, false
	}
	seen := map[string]bool{}
	for _, item := range keys {
		name := ""
		if !edgeWAFAction(item, "IP") {
			key, _ := item.(map[string]any)
			header, _ := key["Header"].(map[string]any)
			name = stringValue(header["Name"])
			transforms, _ := header["TextTransformations"].([]any)
			if len(key) != 1 || len(header) != 2 || !routedWAFHeader.MatchString(name) || len(transforms) != 1 {
				return 0, false
			}
			transform, _ := transforms[0].(map[string]any)
			if _, ok := edgeWAFNumber(transform["Priority"]); !ok || len(transform) != 2 ||
				(transform["Type"] != "NONE" && transform["Type"] != "LOWERCASE") {
				return 0, false
			}
			name = strings.ToLower(name)
		}
		if seen[name] {
			return 0, false
		}
		seen[name] = true
	}
	return 2 + 30*len(keys), true
}

// validateEdgeWebACL validates the resolved CloudFormation control-plane subset.
// It never evaluates traffic or calls AWS. The caller owns the CloudFront Region.
// https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-wafv2-webacl.html
// https://docs.aws.amazon.com/waf/latest/developerguide/limits.html
func validateEdgeWebACL(p map[string]any) (int, error) {
	if !edgeWAFOnly(p, "Scope", "Name", "Description", "DefaultAction", "VisibilityConfig", "Tags", "DataProtectionConfig", "Rules") ||
		p["Scope"] != "CLOUDFRONT" || !edgeWAFAction(p["DefaultAction"], "Allow", "Block") || !edgeWAFVisible(p["VisibilityConfig"]) {
		return 0, wafInvalid("Invalid CloudFront WebACL properties, default action or visibility.")
	}
	if name, supplied := p["Name"]; supplied && !wafName.MatchString(stringValue(name)) {
		return 0, wafInvalid("Invalid WebACL name.")
	}
	if d, supplied := p["Description"]; supplied && (len(stringValue(d)) > 256 || !edgeWAFDescription.MatchString(stringValue(d))) {
		return 0, wafInvalid("Invalid WebACL description.")
	}
	if tags, supplied := p["Tags"]; supplied && !edgeWAFTags(tags) {
		return 0, wafInvalid("Invalid WebACL tags.")
	}
	if config, supplied := p["DataProtectionConfig"]; supplied && !edgeWAFProtection(config) {
		return 0, wafInvalid("Invalid WebACL data protection settings.")
	}
	raw, supplied := p["Rules"]
	rules, ok := raw.([]any)
	if supplied && (!ok || len(rules) > 60) {
		return 0, wafInvalid("Invalid WebACL rules.")
	}
	names, priorities := map[string]bool{}, map[int]bool{}
	capacity, groups, rates := 0, 0, 0
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		name := stringValue(rule["Name"])
		priority, ok := edgeWAFNumber(rule["Priority"])
		statement, _ := rule["Statement"].(map[string]any)
		if len(rule) != 5 || !wafName.MatchString(name) || names[name] || !ok || priorities[priority] ||
			!edgeWAFVisible(rule["VisibilityConfig"]) || len(statement) != 1 {
			return 0, wafInvalid("Invalid WebACL rule, name, priority or visibility.")
		}
		names[name], priorities[priority] = true, true
		var units int
		if managed, isGroup := statement["ManagedRuleGroupStatement"].(map[string]any); isGroup {
			units, ok = edgeWAFManaged(managed)
			ok = ok && edgeWAFAction(rule["OverrideAction"], "None", "Count")
			groups++
		} else if rate, isRate := statement["RateBasedStatement"].(map[string]any); isRate {
			units, ok = edgeWAFRate(rate)
			ok = ok && edgeWAFAction(rule["Action"], "Block", "Count")
			rates++
		} else {
			return 0, wafInvalid("Unsupported WebACL statement.")
		}
		if !ok {
			return 0, wafInvalid("Invalid WebACL statement or rule action.")
		}
		capacity += units
		if groups > 50 || rates > 10 || capacity > 5000 {
			return 0, wafInvalid("WebACL exceeds the rule count or capacity limit.")
		}
	}
	return capacity, nil
}
