package cognitoidp

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
)

// The owner of the pool issues the tokens and does not run the token trigger
// for this sign-in. A claim that the trigger adds therefore becomes an
// attribute of the user, which the owner puts into the ID token.

type claimedUser struct{ pool, sub string }

// userAttributes are the attributes that the pool stores for a user, and the
// ones that the user has without the claims of the token trigger.
type userAttributes struct{ stored, unclaimed map[string]string }

// suppliedClaim is an attribute that holds a claim, and what it held before.
// While a change of the claim runs or has failed, either value can be there.
type suppliedClaim struct {
	values []string
	before string
}

// withoutClaims returns attributes as they were without the trigger's claims.
// An attribute that somebody else has changed since then is not a claim.
func (f *FederatedSignIn) withoutClaims(pool string, attributes map[string]string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := maps.Clone(attributes)
	for name, claim := range f.claims[claimedUser{pool, attributes["sub"]}] {
		if !slices.Contains(claim.values, result[name]) {
			continue
		}
		if result[name] = claim.before; claim.before == "" {
			delete(result, name)
		}
	}
	return result
}

var errUnacceptedClaim = refuse("The user pool did not accept a claim of its pre token generation trigger. The claim must be a mutable custom attribute of the pool.")

// applyClaims runs the token trigger and stores its claims. An answer that
// attributes cannot express changes nothing.
func (f *FederatedSignIn) applyClaims(ctx context.Context, function string, call triggerCall, own poolAttribute, client poolClient, now userAttributes) error {
	claims := map[string]string{}
	if function != "" {
		groups, err := f.groupConfiguration(ctx, call)
		if err != nil {
			return err
		}
		call.attributes = externalAttributes(now.unclaimed)
		answer, err := f.ask(ctx, function, "PreTokenGeneration", "TokenGeneration_HostedAuth", call,
			map[string]any{"groupConfiguration": groups}, map[string]any{"claimsOverrideDetails": nil})
		if err != nil {
			return err
		}
		if claims, err = addedClaims(answer["response"], client.ReadAttributes); err != nil {
			return err
		}
	}
	user := claimedUser{call.pool, own.Value}
	if len(claims) == 0 && maps.Equal(now.stored, now.unclaimed) {
		f.rememberClaims(user, nil)
		return nil
	}
	return f.change(ctx, call, own, func(ctx context.Context, pools ReservedPools, current *poolUser) error {
		// What a function or somebody else has changed since then is no claim.
		unclaimed := maps.Clone(now.unclaimed)
		maps.Copy(unclaimed, difference(now.stored, current.attributes))
		maps.DeleteFunc(unclaimed, func(_, value string) bool { return value == "" })
		wanted := maps.Clone(unclaimed)
		maps.Copy(wanted, claims)
		supplied, possible := map[string]suppliedClaim{}, map[string]suppliedClaim{}
		for name, value := range current.attributes {
			if value != unclaimed[name] {
				possible[name] = suppliedClaim{[]string{value}, unclaimed[name]}
			}
		}
		for name, value := range claims {
			supplied[name] = suppliedClaim{[]string{value}, unclaimed[name]}
			possible[name] = suppliedClaim{append(possible[name].values, value), unclaimed[name]}
		}
		f.rememberClaims(user, possible)
		if err := setAttributes(ctx, pools, call, difference(current.attributes, wanted), errUnacceptedClaim); err != nil {
			return err
		}
		f.rememberClaims(user, supplied)
		return nil
	})
}

func (f *FederatedSignIn) rememberClaims(user claimedUser, claims map[string]suppliedClaim) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if delete(f.claims, user); len(claims) > 0 {
		f.claims[user] = claims
	}
}

// addedClaims reads the answer of a version 1 trigger. It accepts only what a
// custom attribute can carry into the ID token of a client.
func addedClaims(response json.RawMessage, readable []string) (map[string]string, error) {
	var answer struct {
		Details struct {
			Add      map[string]json.RawMessage `json:"claimsToAddOrOverride"`
			Suppress []string                   `json:"claimsToSuppress"`
			Groups   json.RawMessage            `json:"groupOverrideDetails"`
		} `json:"claimsOverrideDetails"`
	}
	if len(response) != 0 && json.Unmarshal(response, &answer) != nil {
		return nil, triggerRefusal{"PreTokenGeneration", unrecognizable}
	}
	details := answer.Details
	if len(details.Suppress) != 0 || len(details.Groups) != 0 && !bytes.Equal(details.Groups, []byte("null")) && !bytes.Equal(details.Groups, []byte("{}")) {
		return nil, refuse("The pre token generation trigger removes claims or overrides groups, which a delegated sign-in cannot apply.")
	}
	claims := map[string]string{}
	for name, raw := range details.Add {
		var value *string
		if json.Unmarshal(raw, &value) != nil || value == nil {
			return nil, triggerRefusal{"PreTokenGeneration", unrecognizable}
		}
		if !customClaim.MatchString(name) || *value == "" || len(*value) > maxPoolAttribute || len(readable) != 0 && !slices.Contains(readable, name) {
			return nil, refuse("The pre token generation trigger adds a claim that is not a custom attribute with a value, or one that the client cannot read. A delegated sign-in cannot apply it.")
		}
		claims[name] = *value
	}
	return claims, nil
}

// groupConfiguration describes the user's groups to the token trigger.
func (f *FederatedSignIn) groupConfiguration(ctx context.Context, call triggerCall) (map[string]any, error) {
	names, roles := []string{}, []string{}
	token := ""
	for {
		input := map[string]string{"UserPoolId": call.pool, "Username": call.user}
		if token != "" {
			input["NextToken"] = token
		}
		var page struct {
			Groups    []struct{ GroupName, RoleArn string }
			NextToken string
		}
		if err := f.owner.Pool(ctx, "AdminListGroupsForUser", input, &page); err != nil {
			return nil, err
		}
		for _, group := range page.Groups {
			names = append(names, group.GroupName)
			if group.RoleArn != "" && !slices.Contains(roles, group.RoleArn) {
				roles = append(roles, group.RoleArn)
			}
		}
		if token = page.NextToken; token == "" {
			return map[string]any{"groupsToOverride": names, "iamRolesToOverride": roles, "preferredRole": nil}, nil
		}
	}
}
