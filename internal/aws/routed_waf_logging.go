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

func (e *localEmulator) createRoutedWAFLog(ctx context.Context, region string, config map[string]any) error {
	return (routedWAFLog{e, region, config}).change(ctx, true)
}

func (e *localEmulator) deleteRoutedWAFLog(ctx context.Context, region string, config map[string]any) error {
	return (routedWAFLog{e, region, config}).change(ctx, false)
}

func (log routedWAFLog) change(ctx context.Context, create bool) error {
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
	if !create {
		return log.remove(ctx)
	}
	exists, err := log.request(ctx, "GetLoggingConfiguration")
	if err != nil {
		return err
	}
	if exists {
		return errRoutedWAFLogConflict
	}
	if _, err := log.request(ctx, "PutLoggingConfiguration"); err != nil {
		return err
	}
	exists, err = log.request(ctx, "GetLoggingConfiguration")
	if err != nil {
		// Only an acknowledged create followed by a fresh exact match permits
		// rollback. A conflicting read never authorizes another mutation.
		if errors.Is(err, errRoutedWAFLogConflict) {
			return errRoutedWAFLogPending
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if log.remove(cleanup) != nil {
			return errRoutedWAFLogPending
		}
		return errRoutedWAFLogVerify
	}
	if !exists {
		return errRoutedWAFLogVerify
	}
	return nil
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
// absence or a successful Delete returns false without an error.
func (log routedWAFLog) request(ctx context.Context, operation string) (bool, error) {
	input := map[string]any{"ResourceArn": log.config["ResourceArn"]}
	if operation == "PutLoggingConfiguration" {
		input = map[string]any{"LoggingConfiguration": log.config}
	}
	data, err := json.Marshal(input)
	if err != nil || ctx.Err() != nil {
		return false, errRoutedWAFLogOwner
	}
	resp, err := log.emulator.invoke(ctx, log.region, "wafv2", http.MethodPost, "/", "application/x-amz-json-1.1", "AWSWAF_20190729."+operation, data)
	if err != nil {
		return false, errRoutedWAFLogOwner
	}
	defer resp.Body.Close()
	const limit = 64 << 10
	data, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || !utf8.Valid(data) {
		return false, errRoutedWAFLogOwner
	}
	var reply map[string]any
	if len(data) > 0 && (!stsUniqueJSON(data) || json.Unmarshal(data, &reply) != nil || reply == nil) {
		return false, errRoutedWAFLogOwner
	}
	if resp.StatusCode != http.StatusOK {
		if operation != "PutLoggingConfiguration" && routedWAFLogAbsent(resp, reply) {
			return false, nil
		}
		return false, errRoutedWAFLogOwner
	}
	if len(resp.Header.Values("X-Amzn-Errortype")) != 0 {
		return false, errRoutedWAFLogOwner
	}
	if operation == "DeleteLoggingConfiguration" && len(reply) == 0 {
		return false, nil
	}
	got, ok := reply["LoggingConfiguration"].(map[string]any)
	if operation == "DeleteLoggingConfiguration" || !ok || len(reply) != 1 {
		return false, errRoutedWAFLogOwner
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

func routedWAFLogAbsent(resp *http.Response, reply map[string]any) bool {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
		return false
	}
	headers := resp.Header.Values("X-Amzn-Errortype")
	kind, present := reply["__type"]
	if _, ambiguous := reply["LoggingConfiguration"]; ambiguous || len(headers) > 1 || !present && len(headers) == 0 {
		return false
	}
	const missing = "WAFNonexistentItemException"
	if present {
		code := stringValue(kind)
		if _, short, ok := strings.Cut(code, "#"); ok {
			code = short
		}
		if code != missing {
			return false
		}
	}
	return len(headers) == 0 || headers[0] == missing
}
