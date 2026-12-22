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

type claimedUser struct{ pool, name string }

// userAttributes are the attributes that the pool stores for a user, and the
// ones that the user has without the claims of the token trigger.
type userAttributes struct{ stored, own map[string]string }

// suppliedClaim is an attribute that holds a claim, and what it held before.
type suppliedClaim struct{ value, before string }

// withoutClaims returns attributes as they were without the trigger's claims.
// An attribute that somebody else has changed since then is not a claim.
func (f *FederatedSignIn) withoutClaims(call triggerCall, attributes map[string]string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := maps.Clone(attributes)
	for name, claim := range f.claims[claimedUser{call.pool, call.user}] {
		if result[name] != claim.value {
			continue
		}
		if result[name] = claim.before; claim.before == "" {
			delete(result, name)
		}
	}
	return result
}

// applyClaims runs the token trigger and stores its claims. An answer that
// attributes cannot express changes nothing.
func (f *FederatedSignIn) applyClaims(ctx context.Context, function string, call triggerCall, client poolClient, now userAttributes) error {
	claims := map[string]string{}
	if function != "" {
		groups, err := f.groupConfiguration(ctx, call)
		if err != nil {
			return err
		}
		call.attributes = externalAttributes(now.own)
		answer, err := f.ask(ctx, function, "PreTokenGeneration", "TokenGeneration_HostedAuth", call,
			map[string]any{"groupConfiguration": groups}, map[string]any{"claimsOverrideDetails": nil})
		if err != nil {
			return err
		}
		if claims, err = addedClaims(answer["response"], client.ReadAttributes); err != nil {
			return err
		}
	}
	wanted := maps.Clone(now.own)
	maps.Copy(wanted, claims)
	if err := f.change(ctx, call, now.stored, wanted); err != nil {
		if ownerSays(err, "InvalidParameterException") {
			return refuse("The user pool did not accept a claim of its pre token generation trigger. The claim must be a mutable custom attribute of the pool.")
		}
		return err
	}
	supplied := map[string]suppliedClaim{}
	for name, value := range claims {
		supplied[name] = suppliedClaim{value, now.own[name]}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.claims, claimedUser{call.pool, call.user})
	if len(supplied) > 0 {
		f.claims[claimedUser{call.pool, call.user}] = supplied
	}
	return nil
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
