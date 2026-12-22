package cognitoidp

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"maps"
	"slices"
	"time"
)

var errUnacceptedUser = refuse("The user pool did not accept the federated user. Check its required attributes, the provider's attribute mapping and the PreSignUp trigger.")

// create adds the user of a first sign-in to the pool. AdminCreateUser would
// also run a PreSignUp trigger, with a source that Cognito never uses for a
// federated user. An import runs no trigger, but it takes seconds and accepts
// a user without a required attribute.
func (f *FederatedSignIn) create(ctx context.Context, pool userPool, trigger string, call triggerCall, attributes map[string]string) error {
	if trigger == "" {
		err := f.owner.Pool(ctx, "AdminCreateUser", map[string]any{"UserPoolId": pool.Id, "Username": call.user, "MessageAction": "SUPPRESS", "UserAttributes": attributeList(attributes)}, nil)
		if ownerSays(err, "InvalidParameterException") {
			return errUnacceptedUser
		}
		return err
	}
	for _, attribute := range pool.SchemaAttributes {
		// The pool itself gives a user the attribute sub.
		if attribute.Required && attribute.Name != "sub" && attributes[attribute.Name] == "" {
			return errUnacceptedUser
		}
	}
	record := maps.Clone(attributes)
	record["cognito:username"], record["cognito:mfa_enabled"] = call.user, "false"
	names := slices.Sorted(maps.Keys(record))
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = record[name]
	}
	var file bytes.Buffer
	if err := csv.NewWriter(&file).WriteAll([][]string{names, values}); err != nil {
		return err
	}
	accepted, err := f.owner.Import(ctx, pool.Id, file.Bytes())
	if ownerSays(err, "UsernameExistsException") {
		return err // Another sign-in has just created this user.
	}
	if err != nil {
		// The import can have finished before it failed to say so.
		return errors.Join(err, f.discard(ctx, call))
	}
	if !accepted {
		return errUnacceptedUser
	}
	return nil
}

// discard removes the user of an unfinished first sign-in. Without its
// identity the user would look like one of the pool's own and block the next
// attempt.
func (f *FederatedSignIn) discard(ctx context.Context, call triggerCall) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := f.owner.Pool(ctx, "AdminDeleteUser", map[string]string{"UserPoolId": call.pool, "Username": call.user}, nil)
	if ownerSays(err, "UserNotFoundException") {
		return nil
	}
	return err
}
