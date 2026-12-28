package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The AWS Emulator evaluates the web ACL of a distribution and writes its log.
// It does not have every rule of the AWS managed rule groups, and it knows a
// request only at its own address. Tenka refuses what the missing rules would
// block, and gives each request the ID and the host name that a viewer sees.

const (
	edgeRequestHeader = "X-Amz-Cf-Id"
	edgeKnownInputs   = "AWSManagedRulesKnownBadInputsRuleSet"
	edgeInspectedBody = 16 << 10 // CloudFront passes the first 16 KB to WAF.
	edgeCheckDeadline = 10 * time.Second
)

// edgeRules are the rules of the group edgeKnownInputs that the emulator does
// not have. AWS publishes examples of what they match, not the patterns.
var edgeRules = []struct {
	name    string
	parts   []string // with the case that AWS uses in a label
	pattern *regexp.Regexp
}{
	{"JavaDeserializationRCE", []string{"Header", "Body", "URIPath", "QueryString"},
		regexp.MustCompile(`(?i)\(java\.lang\.runtime\)|getruntime\(\)\s*\.\s*exec|class\.module\.classloader`)},
	{"ExploitablePaths", []string{"URIPath"}, regexp.MustCompile(`(?i)(^|/)web-inf(/|$)`)},
	{"Log4JRCE", []string{"Header", "QueryString", "Body", "URIPath"},
		regexp.MustCompile(`(?i)\$\{\s*(jndi\s*:|j?n?d?i?\$\{[^{}]*:)`)},
}

// edgeMatch is a rule that matches a request, with its label.
type edgeMatch struct{ name, label string }

// edgeMatches returns the rules that match a request, in the order of AWS.
func edgeMatches(r *http.Request, body []byte) (matches []edgeMatch) {
	parts := map[string][]string{"Body": {string(body)}, "URIPath": {r.URL.EscapedPath()}, "QueryString": {r.URL.RawQuery}}
	for name, values := range r.Header {
		parts["Header"] = append(append(parts["Header"], name), values...)
	}
	decode := []WAFTransformation{{Type: "URL_DECODE"}}
	for part, values := range parts {
		for _, value := range values {
			once := string(wafTransform([]byte(value), decode))
			parts[part] = append(parts[part], once, string(wafTransform([]byte(once), decode)))
		}
	}
	for _, rule := range edgeRules {
		for _, part := range rule.parts {
			if slices.ContainsFunc(parts[part], rule.pattern.MatchString) {
				matches = append(matches, edgeMatch{rule.name + "_" + strings.ToUpper(part), "awswaf:managed:aws:known-bad-inputs:" + rule.name + "_" + part})
			}
		}
	}
	return matches
}

// edgeActions are the actions of a rule. The value is empty without a response
// of its own.
type edgeActions map[string]json.RawMessage

func (a edgeActions) only(name string) bool {
	settings, stated := a[name]
	return stated && len(a) == 1 && (string(settings) == "{}" || string(settings) == "null")
}

// passes reports whether a rule can end the evaluation other than by a refusal.
func (a edgeActions) passes() bool {
	return slices.ContainsFunc([]string{"Allow", "Captcha", "Challenge"}, func(name string) bool { _, stated := a[name]; return stated })
}

func (a edgeActions) counts() bool { _, stated := a["Count"]; return stated }

type edgeRule struct {
	Name                   string
	Priority               int
	Action, OverrideAction edgeActions
	Statement              struct{ ManagedRuleGroupStatement *edgeGroupStatement }
}

type edgeGroupStatement struct {
	VendorName, Name    string
	ScopeDownStatement  json.RawMessage
	ExcludedRules       []struct{ Name string }
	RuleActionOverrides []struct {
		Name        string
		ActionToUse edgeActions
	}
}

type edgeACL struct {
	ARN                  string
	Rules                []edgeRule
	DataProtectionConfig struct {
		DataProtections []struct {
			Field struct {
				FieldType string
				FieldKeys []string
			}
		}
	}
}

// blocks returns the rule of the web ACL and the match that refuse a request.
// The emulator decides about a request that an earlier rule could let pass, and
// about settings that Tenka does not evaluate.
func (acl edgeACL) blocks(matches []edgeMatch) (string, edgeMatch, bool) {
	rules := slices.SortedStableFunc(slices.Values(acl.Rules), func(a, b edgeRule) int { return cmp.Compare(a.Priority, b.Priority) })
	for _, rule := range rules {
		group := rule.Statement.ManagedRuleGroupStatement
		if group == nil {
			if len(rule.Action) == 0 || rule.Action.passes() { // A rule group of the account has no action here.
				break
			}
			continue
		}
		actions := map[string]edgeActions{}
		for _, override := range group.RuleActionOverrides {
			actions[override.Name] = override.ActionToUse
		}
		for _, excluded := range group.ExcludedRules {
			actions[excluded.Name] = edgeActions{"Count": nil}
		}
		if group.VendorName == "AWS" && group.Name == edgeKnownInputs && len(group.ScopeDownStatement) == 0 && !rule.OverrideAction.counts() {
			for _, match := range matches {
				action, stated := actions[match.name]
				if !stated || action.only("Block") {
					return rule.Name, match, true
				}
				if !action.counts() { // This action ends the evaluation.
					return "", edgeMatch{}, false
				}
			}
		}
		for _, action := range actions {
			if action.passes() {
				return "", edgeMatch{}, false
			}
		}
	}
	return "", edgeMatch{}, false
}

// edgeLogging is the logging configuration of a web ACL.
type edgeLogging struct {
	LogDestinationConfigs []string
	RedactedFields        []struct {
		SingleHeader                 *struct{ Name string }
		UriPath, QueryString, Method *struct{}
	}
	LoggingFilter *struct {
		DefaultBehavior string
		Filters         []struct {
			Behavior, Requirement string
			Conditions            []struct {
				ActionCondition    *struct{ Action string }
				LabelNameCondition *struct{ LabelName string }
			}
		}
	}
}

// keeps reports whether the filter leaves the record of a refusal in the log.
func (l edgeLogging) keeps(label string) bool {
	if l.LoggingFilter == nil {
		return true
	}
	for _, filter := range l.LoggingFilter.Filters {
		met := 0
		for _, condition := range filter.Conditions {
			if condition.ActionCondition != nil && condition.ActionCondition.Action == "BLOCK" || condition.LabelNameCondition != nil && condition.LabelNameCondition.LabelName == label {
				met++
			}
		}
		if met == len(filter.Conditions) || met != 0 && filter.Requirement == "MEETS_ANY" {
			return filter.Behavior == "KEEP"
		}
	}
	return l.LoggingFilter.DefaultBehavior == "KEEP"
}

const (
	edgeLogGroupPrefix = "aws-waf-logs-"
	redacted           = "REDACTED"
)

// edgeRecord is the log record of a refused request, without the fields that
// the web ACL or its logging configuration protects.
func edgeRecord(r *http.Request, distribution, request string, at time.Time, acl edgeACL, logging edgeLogging, rule string, match edgeMatch) map[string]any {
	uri, query, method := r.URL.EscapedPath(), r.URL.RawQuery, r.Method
	hidden := map[string]bool{}
	for _, field := range logging.RedactedFields {
		switch {
		case field.SingleHeader != nil:
			hidden[strings.ToLower(field.SingleHeader.Name)] = true
		case field.UriPath != nil:
			uri = redacted
		case field.QueryString != nil:
			query = redacted
		case field.Method != nil:
			method = redacted
		}
	}
	for _, protection := range acl.DataProtectionConfig.DataProtections {
		switch protection.Field.FieldType {
		case "SINGLE_HEADER":
			for _, name := range protection.Field.FieldKeys {
				hidden[strings.ToLower(name)] = true
			}
		case "SINGLE_COOKIE":
			hidden["cookie"] = true
		case "SINGLE_QUERY_ARGUMENT", "QUERY_STRING":
			query = redacted
		}
	}
	type pair struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	headers := []pair{{"host", r.Host}}
	if hidden["host"] {
		headers[0].Value = redacted
	}
	for name, values := range r.Header {
		name = strings.ToLower(name)
		for _, value := range values {
			if hidden[name] {
				value = redacted
			}
			headers = append(headers, pair{name, value})
		}
	}
	slices.SortStableFunc(headers[1:], func(a, b pair) int { return strings.Compare(a.Name, b.Name) })
	viewer, _, _ := net.SplitHostPort(r.RemoteAddr)
	none := []any{}
	return map[string]any{
		"timestamp": at.UnixMilli(), "formatVersion": 1, "webaclId": acl.ARN,
		"terminatingRuleId": rule, "terminatingRuleType": "MANAGED_RULE_GROUP", "action": "BLOCK",
		"terminatingRuleMatchDetails": none, "nonTerminatingMatchingRules": none, "rateBasedRuleList": none,
		"httpSourceName": "CF", "httpSourceId": distribution,
		"ruleGroupList": []any{map[string]any{
			"ruleGroupId": "AWS#" + edgeKnownInputs, "terminatingRule": map[string]any{"ruleId": match.name, "action": "BLOCK"},
			"nonTerminatingMatchingRules": none, "excludedRules": nil,
		}},
		"labels":      []any{map[string]any{"name": match.label}},
		"httpRequest": map[string]any{"clientIp": viewer, "country": "-", "headers": headers, "uri": uri, "args": query, "httpVersion": r.Proto, "httpMethod": method, "requestId": request},
	}
}

// refuses reports whether the web ACL of a distribution blocks a request that
// matches, and writes the record of it to the log of the web ACL.
func (e *localEmulator) refuses(r *http.Request, distribution, request string, matches []edgeMatch) bool {
	ctx, cancel := context.WithTimeout(r.Context(), edgeCheckDeadline)
	defer cancel()
	var present struct {
		ACL string `xml:"DistributionConfig>WebACLId"`
	}
	answer, status, err := readEmulator(e.invoke(ctx, cloudFrontRegion, "cloudfront", http.MethodGet, viewerListPath+"/"+distribution, "", "", nil))
	if err != nil || status != http.StatusOK || xml.Unmarshal(answer, &present) != nil {
		return false
	}
	arn := webACLARN.FindStringSubmatch(present.ACL)
	if arn == nil {
		return false
	}
	var stated struct{ WebACL edgeACL }
	if e.jsonCall(ctx, cloudFrontRegion, "wafv2", cognitoMedia, readsWebACL, map[string]string{"Name": arn[3], "Id": arn[4], "Scope": wafScopes[arn[2]]}, &stated) != nil {
		return false
	}
	acl := stated.WebACL
	acl.ARN = present.ACL
	rule, match, blocked := acl.blocks(matches)
	if !blocked {
		return false
	}
	var configured struct{ LoggingConfiguration edgeLogging }
	if e.jsonCall(ctx, cloudFrontRegion, "wafv2", cognitoMedia, readsLogging, map[string]string{loggedACL: acl.ARN}, &configured) != nil {
		return true // Without a configuration, there is no log.
	}
	logging, now := configured.LoggingConfiguration, time.Now()
	for _, destination := range logging.LogDestinationConfigs {
		_, group, found := strings.Cut(destination, ":log-group:")
		if group = strings.TrimSuffix(group, ":*"); !found || !logging.keeps(match.label) {
			continue
		}
		record, err := json.Marshal(edgeRecord(r, distribution, request, now, acl, logging, rule, match))
		if err == nil {
			// The emulator names its stream so. An error can mean that it is there.
			place := map[string]any{"logGroupName": group, "logStreamName": "Global_" + arn[3] + "_" + arn[4]}
			_ = e.jsonCall(ctx, cloudFrontRegion, "logs", cognitoMedia, "CreateLogStream", place, nil)
			place["logEvents"] = []any{map[string]any{"timestamp": now.UnixMilli(), "message": string(record)}}
			err = e.jsonCall(ctx, cloudFrontRegion, "logs", cognitoMedia, "PutLogEvents", place, nil)
		}
		if err != nil {
			log.Printf("The record of a request that a web ACL refused is missing in the log group %s", group)
		}
	}
	return true
}

// edgeRefusal is the page of CloudFront for a request that WAF blocks.
const edgeRefusal = `<!DOCTYPE HTML PUBLIC "-//W3C//DTD HTML 4.01 Transitional//EN" "http://www.w3.org/TR/html4/loose.dtd">
<HTML><HEAD><META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=iso-8859-1">
<TITLE>ERROR: The request could not be satisfied</TITLE>
</HEAD><BODY>
<H1>403 ERROR</H1>
<H2>The request could not be satisfied.</H2>
<HR noshade size="1px">
Request blocked.
<BR clear="all">
<HR noshade size="1px">
<PRE>
Generated by cloudfront (CloudFront)
Request ID: `

// site serves a distribution under its address. The AWS Emulator applies its
// behaviors, functions and origin access. No credentials of Tenka go there. The
// emulator knows a distribution without a domain name of Tenka by the Host header,
// and then takes the whole path for the one of the viewer.
func (e *localEmulator) site(address, id string) http.Handler {
	root := ""
	if named(address) {
		root = distributionRoot + id
	}
	pages := e.below(root, edgeAnswer)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		random := make([]byte, 16)
		_, _ = rand.Read(random)
		request := hex.EncodeToString(random)
		r.Header.Del(edgeRequestHeader) // CloudFront sets it.
		var body []byte
		if r.ContentLength != 0 { // It is -1 without a stated length.
			withoutDeadlines(w)
			var err error
			if body, err = io.ReadAll(io.LimitReader(r.Body, edgeInspectedBody)); err != nil {
				http.Error(w, "Invalid viewer request", http.StatusBadRequest)
				return
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		}
		if matches := edgeMatches(r, body); len(matches) != 0 && e.refuses(r, id, request, matches) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Server", "CloudFront")
			w.Header().Set("X-Cache", "Error from cloudfront")
			w.Header().Set(edgeRequestHeader, request)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, edgeRefusal+request+"\n</PRE>\n</BODY></HTML>\n")
			return
		}
		r.Header.Set(edgeRequestHeader, request)
		pages.ServeHTTP(w, r)
	})
}

// edgeAnswer gives an answer the ID that the log of the web ACL has. The page
// for a refused request states it too.
func edgeAnswer(resp *http.Response) error {
	present, request := resp.Header.Get(edgeRequestHeader), resp.Request.Header.Get(edgeRequestHeader)
	if present == "" || request == "" {
		return nil
	}
	resp.Header.Set(edgeRequestHeader, request)
	if resp.StatusCode < 400 || len(present) != len(request) || resp.Header.Get("X-Cache") != "Error from cloudfront" || resp.ContentLength <= 0 || resp.ContentLength > 4<<10 {
		return nil
	}
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(bytes.ReplaceAll(page, []byte(present), []byte(request))))
	return err
}

// Parts of a log record of the emulator. A quotation mark in a value has a
// backslash, so no viewer can write one of these.
var (
	edgeSource    = regexp.MustCompile(`"httpSourceName":"CF","httpSourceId":"([A-Z0-9]{1,64})"`)
	edgeHost      = regexp.MustCompile(`\{"name":"host","value":"127\.0\.0\.1(:[0-9]+)?"\}`)
	edgeNoHost    = `{"name":"host","value":"` + redacted + `"}`
	edgeRequestID = regexp.MustCompile(`,?\{"name":"x-amz-cf-id","value":"([0-9a-f]{32})"\}`)
	edgeLocalHost = regexp.MustCompile(`(,?)\{"(?:ruleId|name)":"(?:[^"]*#)?(?:awswaf:managed:aws:known-bad-inputs:)?(?i:Host_localhost_HEADER)"(?:,"action":"COUNT")?\}(,?)`)
)

// nameRecord gives a log record of the emulator the host name and the ID of the
// request. The rule for the host localhost counts only the emulator's address.
// A redacted host stays so.
func nameRecord(record string) string {
	source := edgeSource.FindStringSubmatch(record)
	if source == nil || !edgeHost.MatchString(record) && !strings.Contains(record, edgeNoHost) {
		return record
	}
	record = edgeHost.ReplaceAllLiteralString(record, `{"name":"host","value":"`+distributionName(source[1])+`"}`)
	record = edgeLocalHost.ReplaceAllStringFunc(record, func(item string) string {
		if strings.HasPrefix(item, ",") && strings.HasSuffix(item, ",") {
			return ","
		}
		return ""
	})
	if request := edgeRequestID.FindStringSubmatch(record); request != nil {
		record = edgeRequestID.ReplaceAllLiteralString(record, "")
		record = strings.Replace(record, `"httpRequest":{`, `"httpRequest":{"requestId":"`+request[1]+`",`, 1)
	}
	return record
}

// readsRecords reports whether a request reads the events of a log of WAF.
func readsRecords(target string, body []byte) bool {
	operation, found := strings.CutPrefix(target, routeTargets["logs"])
	var from struct{ LogGroupName, LogGroupIdentifier string }
	return found && (operation == "FilterLogEvents" || operation == "GetLogEvents") && json.Unmarshal(body, &from) == nil &&
		(strings.HasPrefix(from.LogGroupName, edgeLogGroupPrefix) || strings.Contains(from.LogGroupIdentifier, edgeLogGroupPrefix))
}

// nameRecords corrects the records in an answer of CloudWatch Logs.
func nameRecords(answer []byte) []byte {
	var page map[string]json.RawMessage
	var events []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(answer))
	if decoder.Decode(&page) != nil {
		return answer
	}
	decoder = json.NewDecoder(bytes.NewReader(page["events"]))
	decoder.UseNumber()
	if decoder.Decode(&events) != nil {
		return answer
	}
	for _, event := range events {
		if message, ok := event["message"].(string); ok {
			event["message"] = nameRecord(message)
		}
	}
	var err error
	if page["events"], err = json.Marshal(events); err != nil {
		return answer
	}
	if named, err := json.Marshal(page); err == nil {
		return named
	}
	return answer
}
