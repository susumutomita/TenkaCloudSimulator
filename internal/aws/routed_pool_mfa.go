package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const routedPoolType = "AWS::Cognito::UserPool"

var (
	errPoolPlan     = errors.New("unsupported software token user pool template")
	errPoolMFA      = errors.New("cannot verify software token MFA on the new pool")
	errPoolUnread   = errors.New("the owner of the user pools did not answer")
	poolCreateToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)
	poolSuffix      = regexp.MustCompile(`^[a-zA-Z0-9]{1,55}$`)
)

// CreateUserPool interprets ON/OPTIONAL as SMS. CloudFormation's
// SOFTWARE_TOKEN_MFA is a separate SetUserPoolMfaConfig operation.
// Only stage new pools without consumers. No client, nested stack or
// executable resource can run before MFA has been read back.
func planRoutedPoolMFA(template string) (string, map[string]string, error) {
	if !strings.Contains(template, routedPoolType) || !strings.Contains(template, "SOFTWARE_TOKEN_MFA") {
		return template, nil, nil
	}
	var doc, extra yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(template))
	nodes := 0
	if len(template) > stackIntrinsicStringBytes || dec.Decode(&doc) != nil || len(doc.Content) != 1 || dec.Decode(&extra) != io.EOF || !validRoutedStackTree(doc.Content[0], 1, &nodes) {
		return "", nil, errPoolPlan
	}
	sections := routedStackFields(doc.Content[0])
	entries := routedStackFields(sections["Resources"])
	modes := map[string]string{}
	for id, entry := range entries {
		fields := routedStackFields(entry)
		if fields["Type"] == nil || fields["Type"].Value != routedPoolType {
			continue
		}
		props := routedStackFields(fields["Properties"])
		factors := props["EnabledMfas"]
		if factors == nil || !slices.ContainsFunc(factors.Content, func(n *yaml.Node) bool { return n.Value == "SOFTWARE_TOKEN_MFA" }) {
			continue
		}
		mode := props["MfaConfiguration"]
		if !stackConditionalName.MatchString(id) || fields["Type"].ShortTag() != "!!str" ||
			factors.ShortTag() != "!!seq" || len(factors.Content) != 1 || factors.Content[0].ShortTag() != "!!str" ||
			mode == nil || mode.ShortTag() != "!!str" || (mode.Value != "ON" && mode.Value != "OPTIONAL") ||
			props["SmsMfaConfiguration"] != nil || props["SoftwareTokenMfaConfiguration"] != nil {
			return "", nil, errPoolPlan
		}
		for field, n := range fields {
			switch field {
			case "Type", "Properties", "Metadata":
			case "DeletionPolicy", "UpdateReplacePolicy":
				if n.ShortTag() != "!!str" || n.Value != "Delete" {
					return "", nil, errPoolPlan
				}
			default:
				return "", nil, errPoolPlan
			}
		}
		if guard := props["DeletionProtection"]; guard != nil && (guard.ShortTag() != "!!str" || guard.Value != "INACTIVE") {
			return "", nil, errPoolPlan
		}
		modes[id] = mode.Value
		n := fields["Properties"]
		keep := n.Content[:0]
		for i := 0; i < len(n.Content); i += 2 {
			if key := n.Content[i].Value; key != "MfaConfiguration" && key != "EnabledMfas" {
				keep = append(keep, n.Content[i], n.Content[i+1])
			}
		}
		n.Content = keep
	}
	if len(modes) == 0 {
		return template, nil, nil
	}
	if len(modes) > 8 || len(modes) != len(entries) || sections["Transform"] != nil || sections["Globals"] != nil || strings.Contains(template, "Fn::Transform") {
		return "", nil, errPoolPlan
	}
	var body []byte
	var err error
	if json.Valid([]byte(template)) {
		var model map[string]any
		d := json.NewDecoder(strings.NewReader(template))
		d.UseNumber()
		if d.Decode(&model) != nil {
			return "", nil, errPoolPlan
		}
		for id := range modes {
			props := object(object(object(model["Resources"])[id])["Properties"])
			delete(props, "MfaConfiguration")
			delete(props, "EnabledMfas")
		}
		body, err = json.Marshal(model)
	} else {
		body, err = yaml.Marshal(&doc)
	}
	if err != nil || len(body) > stackIntrinsicStringBytes {
		return "", nil, errPoolPlan
	}
	return string(body), modes, nil
}

// In a single-writer backend a token can outlive the router. Never adopt
// (or roll back) a prior stack returned for a replayed provider request.
func (p *routedPlan) newPoolStack(ctx context.Context, e *localEmulator) bool {
	if !stackCreateName.MatchString(p.name) {
		return false
	}
	q := cfnFields("DescribeStacks", "")
	q.Del("StackName")
	data, status, err := e.stackQuery(ctx, p.region, q)
	if err != nil || status != http.StatusOK {
		return false
	}
	inventory, err := routedResponse("DescribeStacks", data)
	var envelope struct {
		Lists []struct {
			Items []struct{} `xml:",any"`
		} `xml:"DescribeStacksResult>Stacks"`
	}
	if err != nil || xml.Unmarshal(data, &envelope) != nil || len(envelope.Lists) != 1 || len(envelope.Lists[0].Items) != len(inventory.Stacks) {
		return false
	}
	for _, item := range inventory.Stacks {
		owner := routedPlan{region: p.region, name: item.Name, poolMFA: p.poolMFA}
		if !stackCreateName.MatchString(item.Name) || item.Name == p.name || !owner.accept(item.ID, "") {
			return false
		}
	}
	return true
}

// A retry may only read previously committed identities. Never reapply a
// policy or run creation rollback against a stack in use.
func (p *routedPlan) verifyPoolRetry(ctx context.Context, e *localEmulator) bool {
	if p.created == "" || len(p.poolMFA) == 0 {
		return false
	}
	for _, op := range []string{"DescribeStacks", "DescribeStackResources"} {
		result, err := p.query(ctx, e, op)
		if err != nil || p.verifyRead(op, result) != nil {
			return false
		}
	}
	// A sign-in can have lifted a requirement for a moment.
	release, err := e.pools.read(ctx)
	if err != nil {
		return false
	}
	defer release()
	for logical, mode := range p.poolMFA {
		result, err := e.poolOperation(ctx, p.region, "GetUserPoolMfaConfig", map[string]any{"UserPoolId": p.physical[logical]})
		if err != nil || !matchesPoolMFA(result, mode) {
			return false
		}
	}
	return true
}

func matchesPoolMFA(result map[string]any, mode string) bool {
	totp := object(result["SoftwareTokenMfaConfiguration"])
	return len(result) == 2 && result["MfaConfiguration"] == mode && len(totp) == 1 && totp["Enabled"] == true
}

func (p *routedPlan) configureMFA(ctx context.Context, e *localEmulator) error {
	ids := slices.Sorted(maps.Keys(p.poolMFA))
	seen := make(map[string]bool, len(ids))
	for _, logical := range ids {
		pool := p.physical[logical]
		suffix, ok := strings.CutPrefix(pool, p.region+"_")
		if !ok || !poolSuffix.MatchString(suffix) || seen[pool] {
			return errPoolMFA
		}
		seen[pool] = true
	}
	// Every step can run again: nobody can add a client until all are done.
	release, err := e.pools.read(ctx)
	if err != nil {
		return errStackRunning
	}
	defer release()
	for _, logical := range ids {
		pool, mode := p.physical[logical], p.poolMFA[logical]
		out, err := e.poolOperation(ctx, p.region, "ListUserPoolClients", map[string]any{"UserPoolId": pool, "MaxResults": 1})
		clients, listed := out["UserPoolClients"].([]any)
		if err == nil && (!listed || len(clients) == 0 && len(out) != 1) {
			err = errPoolUnread // There can be a client that this answer leaves out.
		}
		if errors.Is(err, errPoolUnread) {
			return errStackRunning
		}
		if err != nil || len(clients) != 0 {
			return errPoolMFA
		}
		for _, op := range []string{"SetUserPoolMfaConfig", "GetUserPoolMfaConfig"} {
			in := map[string]any{"UserPoolId": pool}
			if op == "SetUserPoolMfaConfig" {
				in["MfaConfiguration"] = mode
				in["SoftwareTokenMfaConfiguration"] = map[string]bool{"Enabled": true}
			}
			result, err := e.poolOperation(ctx, p.region, op, in)
			if _, said := result["MfaConfiguration"].(string); err == nil && !said {
				err = errPoolUnread
			}
			if errors.Is(err, errPoolUnread) {
				return errStackRunning
			}
			if err != nil || !matchesPoolMFA(result, mode) {
				return errPoolMFA
			}
		}
	}
	return nil
}

// poolRefusals are the errors after which the same request can never succeed.
var poolRefusals = map[string]bool{"InvalidParameterException": true, "NotAuthorizedException": true, "ResourceNotFoundException": true}

// poolOperation calls the owner of the user pools. Only a complete answer
// decides: a result, or one of poolRefusals, which is errPoolMFA. Every other one
// is errPoolUnread. The state of the pool is then unknown, not wrong.
func (e *localEmulator) poolOperation(ctx context.Context, region, op string, input map[string]any) (map[string]any, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, errPoolMFA
	}
	const service = "cognito-idp"
	resp, err := e.invoke(ctx, region, service, http.MethodPost, "/", "application/x-amz-json-1.1", routeTargets[service]+op, payload)
	if err != nil {
		return nil, errPoolUnread
	}
	defer resp.Body.Close()
	const max = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	var result map[string]any
	if err != nil || len(body) > max || !utf8.Valid(body) || !stsUniqueJSON(body) || json.Unmarshal(body, &result) != nil {
		return nil, errPoolUnread
	}
	kind, failed := result["__type"].(string)
	switch {
	case resp.StatusCode == http.StatusOK && !failed && resp.Header.Get("X-Amzn-Errortype") == "":
		return result, nil
	case resp.StatusCode/100 == 4 && poolRefusals[kind[strings.LastIndex(kind, "#")+1:]]:
		return nil, errPoolMFA
	}
	return nil, errPoolUnread
}

// Do not infer ownership from a display name after an ambiguous write.
// Retain a fence but never send an unverified ID to DeleteStack.
func (rs *routedStacks) holdUnconfirmed(p *routedPlan, action string) {
	if len(p.poolMFA) == 0 {
		return
	}
	switch action {
	case "CreateStack", "CreateChangeSet":
		p.failed = true
		rs.plans["unconfirmed:"+p.region+":"+p.name] = p
	case "ExecuteChangeSet":
		p.failed = true
	}
}

// DeleteStack acknowledges the request before deletion finishes.
func (p *routedPlan) confirmPoolDeletion(ctx context.Context, e *localEmulator) bool {
	if len(p.poolMFA) == 0 {
		return true
	}
	for {
		state, err := p.query(ctx, e, "DescribeStacks")
		if err != nil {
			return false
		}
		switch state.Stacks[0].Status {
		case "DELETE_COMPLETE":
			return true
		case "DELETE_IN_PROGRESS":
			select {
			case <-ctx.Done():
				return false
			case <-time.After(100 * time.Millisecond):
			}
		default:
			return false
		}
	}
}

// Both signed request paths hold the read lock through the provider call.
// A client cannot be attached while a pool is awaiting verification. When
// cleanup fails, fence the affected pool until its stack can be removed.
func (rs *routedStacks) poolAccess(region string, targets []string, body []byte) bool {
	if len(targets) != 1 {
		return false
	}
	for _, p := range rs.plans {
		if !p.failed && !p.running || len(p.poolMFA) == 0 || p.region != region {
			continue
		}
		var in map[string]any
		if !stsUniqueJSON(body) || json.Unmarshal(body, &in) != nil {
			return false
		}
		id, valid := in["UserPoolId"].(string)
		if !valid || id == "" {
			// Directory-wide operations and client-ID authentication do not
			// attach a client to a pool. An unfinished pool has no clients.
			return targets[0] != routeTargets["cognito-idp"]+"CreateUserPoolClient"
		}
		for k := range in {
			if k != "UserPoolId" && strings.EqualFold(k, "UserPoolId") {
				return false
			}
		}
		for logical := range p.poolMFA {
			if pool := p.physical[logical]; id == pool || pool == "" && targets[0] == routeTargets["cognito-idp"]+"CreateUserPoolClient" {
				return false
			}
		}
	}
	return true
}
