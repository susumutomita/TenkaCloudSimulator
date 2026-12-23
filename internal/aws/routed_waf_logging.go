package aws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var routedWAFHeader = regexp.MustCompile("^[!#$%&'*+.^_\x60|~A-Za-z0-9-]{1,64}$")

func validRoutedWAFRedactions(value any) bool {
	fields, ok := value.([]any)
	if !ok || len(fields) == 0 || len(fields) > 100 {
		return false
	}
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		item, _ := field.(map[string]any)
		header, _ := item["SingleHeader"].(map[string]any)
		name := stringValue(header["Name"])
		if len(item) != 1 || len(header) != 1 || !routedWAFHeader.MatchString(name) {
			return false
		}
		name = strings.ToLower(name)
		if seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func validRoutedWAFLog(region string, config map[string]any) bool {
	if !slices.Contains(Regions, region) || len(config) < 2 || len(config) > 3 {
		return false
	}
	if fields, ok := config["RedactedFields"]; ok {
		if !validRoutedWAFRedactions(fields) {
			return false
		}
	} else if len(config) != 2 {
		return false
	}
	acl := stringValue(config["ResourceArn"])
	if len(acl) > 2048 {
		return false
	}
	rest, ok := strings.CutPrefix(acl, "arn:aws:wafv2:"+region+":")
	account, resource, _ := strings.Cut(rest, ":")
	parts := strings.Split(resource, "/")
	if !ok || !stsAccount.MatchString(account) || len(parts) != 4 ||
		(parts[0] != "regional" && !(parts[0] == "global" && region == "us-east-1")) ||
		parts[1] != "webacl" || !wafName.MatchString(parts[2]) || !wafUUID.MatchString(parts[3]) {
		return false
	}
	destinations, _ := config["LogDestinationConfigs"].([]any)
	if len(destinations) != 1 {
		return false
	}
	group, ok := strings.CutPrefix(stringValue(destinations[0]), "arn:aws:logs:"+region+":"+account+":log-group:")
	// CloudFormation's LogGroup.Arn can include :*. Preserve the exact ARN on the wire.
	group = strings.TrimSuffix(group, ":*")
	return ok && strings.HasPrefix(group, "aws-waf-logs-") && logsGroupName.MatchString(group)
}

var (
	errRoutedWAFLogUnread   = errors.New("the owner of the WAF logging configuration did not answer")
	errRoutedWAFLogOwner    = errors.New("local WAF logging configuration unavailable")
	errRoutedWAFLogConflict = errors.New("local WAF logging configuration is not owned by this resource")
	errRoutedWAFLogPending  = errors.New("local WAF logging cleanup remains pending")
	errRoutedWAFLogVerify   = errors.New("local WAF logging change could not be verified")
	routedWAFLogActive      sync.Map
)

type routedWAFLog struct {
	emulator *localEmulator
	region   string
	config   map[string]any
}

// createRoutedWAFLog can run again after errStackRunning, with the result of the
// run before in sent: whether a Put can have stored this configuration. One that
// was there before the first Put is never adopted.
func (e *localEmulator) createRoutedWAFLog(ctx context.Context, region string, config map[string]any, sent bool) (bool, error) {
	err := (routedWAFLog{e, region, config}).change(ctx, func(ctx context.Context, log routedWAFLog) (err error) {
		sent, err = log.create(ctx, sent)
		return err
	})
	return sent, err
}

func (e *localEmulator) deleteRoutedWAFLog(ctx context.Context, region string, config map[string]any) error {
	return (routedWAFLog{e, region, config}).change(ctx, func(ctx context.Context, log routedWAFLog) error { return log.remove(ctx) })
}

func (log routedWAFLog) change(ctx context.Context, apply func(context.Context, routedWAFLog) error) error {
	if log.emulator == nil || log.emulator.transport == nil || !validRoutedWAFLog(log.region, log.config) {
		return errors.New("invalid local WAF logging configuration")
	}
	// Put is an upsert without a lock token. Never run two provider mutations
	// against the same web ACL concurrently in this simulator.
	key := [2]string{log.emulator.host, stringValue(log.config["ResourceArn"])}
	if _, busy := routedWAFLogActive.LoadOrStore(key, struct{}{}); busy {
		return errors.New("local WAF logging change already in progress")
	}
	defer routedWAFLogActive.Delete(key)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return apply(ctx, log)
}

// create fails only after a complete answer. Every other one leaves the
// configuration unknown, not wrong, and the next request for the stack goes on.
func (log routedWAFLog) create(ctx context.Context, sent bool) (bool, error) {
	exists, err := log.request(ctx, "GetLoggingConfiguration")
	switch {
	case errors.Is(err, errRoutedWAFLogUnread):
		return sent, errStackRunning
	case sent && errors.Is(err, errRoutedWAFLogConflict):
		return true, errRoutedWAFLogPending
	case err != nil:
		return sent, err
	case exists && !sent:
		return false, errRoutedWAFLogConflict
	case exists:
		return true, nil
	}
	if _, err := log.request(ctx, "PutLoggingConfiguration"); errors.Is(err, errRoutedWAFLogUnread) {
		return true, errStackRunning
	} else if err != nil {
		return sent, err
	}
	exists, err = log.request(ctx, "GetLoggingConfiguration")
	switch {
	case errors.Is(err, errRoutedWAFLogUnread):
		return true, errStackRunning
	case err != nil:
		// A conflicting read never authorizes another mutation.
		return true, errRoutedWAFLogPending
	case !exists:
		return true, errRoutedWAFLogVerify
	}
	return true, nil
}

func (log routedWAFLog) remove(ctx context.Context) error {
	exists, err := log.request(ctx, "GetLoggingConfiguration")
	if err != nil || !exists {
		return err
	}
	if _, err := log.request(ctx, "DeleteLoggingConfiguration"); err != nil {
		return err
	}
	exists, err = log.request(ctx, "GetLoggingConfiguration")
	if err != nil {
		return err
	}
	if exists {
		return errRoutedWAFLogVerify
	}
	return nil
}

// Get and Put must return the expected configuration. Only a typed WAF
// absence or a successful Delete returns false without an error. The other
// complete answers are errRoutedWAFLogConflict and, for one of
// routedWAFLogRefusals, errRoutedWAFLogOwner. Everything else is
// errRoutedWAFLogUnread.
func (log routedWAFLog) request(ctx context.Context, operation string) (bool, error) {
	input := map[string]any{"ResourceArn": log.config["ResourceArn"]}
	if operation == "PutLoggingConfiguration" {
		input = map[string]any{"LoggingConfiguration": log.config}
	}
	data, err := json.Marshal(input)
	if err != nil {
		return false, errRoutedWAFLogOwner
	}
	resp, err := log.emulator.invoke(ctx, log.region, "wafv2", http.MethodPost, "/", "application/x-amz-json-1.1", "AWSWAF_20190729."+operation, data)
	if err != nil {
		return false, errRoutedWAFLogUnread
	}
	defer resp.Body.Close()
	const limit = 64 << 10
	data, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || !utf8.Valid(data) {
		return false, errRoutedWAFLogUnread
	}
	var reply map[string]any
	if len(data) > 0 && (!stsUniqueJSON(data) || json.Unmarshal(data, &reply) != nil || reply == nil) {
		return false, errRoutedWAFLogUnread
	}
	if resp.StatusCode != http.StatusOK {
		code := routedWAFLogFailure(resp, reply)
		if operation != "PutLoggingConfiguration" && code == routedWAFLogMissing {
			return false, nil
		}
		if routedWAFLogRefusals[code] {
			return false, errRoutedWAFLogOwner
		}
		return false, errRoutedWAFLogUnread
	}
	if len(resp.Header.Values("X-Amzn-Errortype")) != 0 {
		return false, errRoutedWAFLogUnread
	}
	if operation == "DeleteLoggingConfiguration" && len(reply) == 0 {
		return false, nil
	}
	got, ok := reply["LoggingConfiguration"].(map[string]any)
	if operation == "DeleteLoggingConfiguration" || !ok || len(reply) != 1 {
		return false, errRoutedWAFLogUnread
	}
	for field, expected := range map[string]any{"ManagedByFirewallManager": false, "LogType": "WAF_LOGS", "LogScope": "CUSTOMER"} {
		if v, present := got[field]; present && v != expected {
			return false, errRoutedWAFLogConflict
		}
		delete(got, field)
	}
	if fields, ok := got["RedactedFields"].([]any); ok && len(fields) == 0 {
		delete(got, "RedactedFields")
	}
	if !reflect.DeepEqual(got, log.config) {
		return false, errRoutedWAFLogConflict
	}
	return true, nil
}

const routedWAFLogMissing = "WAFNonexistentItemException"

// routedWAFLogRefusals are the errors after which the same request can never
// succeed.
var routedWAFLogRefusals = map[string]bool{
	routedWAFLogMissing: true, "WAFInvalidParameterException": true, "WAFInvalidOperationException": true,
	"WAFLogDestinationPermissionIssueException": true, "WAFServiceLinkedRoleErrorException": true,
	"WAFLimitsExceededException": true, "AccessDeniedException": true,
}

// routedWAFLogFailure returns the error code of a client error. It returns ""
// if the header and the body do not name one and the same.
func routedWAFLogFailure(resp *http.Response, reply map[string]any) string {
	headers := resp.Header.Values("X-Amzn-Errortype")
	kind, present := reply["__type"]
	_, ambiguous := reply["LoggingConfiguration"]
	if resp.StatusCode/100 != 4 || ambiguous || len(headers) > 1 || !present && len(headers) == 0 {
		return ""
	}
	if !present {
		return headers[0]
	}
	code := stringValue(kind)
	if _, short, ok := strings.Cut(code, "#"); ok {
		code = short
	}
	if len(headers) == 1 && headers[0] != code {
		return ""
	}
	return code
}
