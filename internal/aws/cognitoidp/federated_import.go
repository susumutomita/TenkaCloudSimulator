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

// importMark is the attribute that carries a random value from an import to the
// user that it makes. An import cannot choose the sub, and no answer about its
// job names it. The attribute gets its own value before the user can sign in.
const importMark = "zoneinfo"

// create adds the user of a first sign-in to the pool. AdminCreateUser would
// also run a PreSignUp trigger, with a source that Cognito never uses for a
// federated user. An import runs no trigger, but it takes seconds and accepts
// a user without a required attribute.
//
// create returns the proof that a user is the one that it made: the sub in the
// answer, or the mark of its import. A user that is there after a lost answer
// has neither, and can be somebody else's. It stays, and the next sign-in
// reports it.
func (f *FederatedSignIn) create(ctx context.Context, pool userPool, trigger string, call triggerCall, attributes map[string]string) (own poolAttribute, err error) {
	if trigger == "" {
		var created struct {
			User struct{ Attributes []poolAttribute }
		}
		// The proof must not get lost because the browser leaves.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		err := f.owner.Pool(ctx, "AdminCreateUser", map[string]any{"UserPoolId": pool.Id, "Username": call.user, "MessageAction": "SUPPRESS", "UserAttributes": attributeList(attributes)}, &created)
		if ownerSays(err, "InvalidParameterException") {
			return own, errUnacceptedUser
		}
		if err != nil {
			return own, err
		}
		for _, attribute := range created.User.Attributes {
			if attribute.Name == "sub" {
				return attribute, nil
			}
		}
		return own, errors.New("the user pool did not identify the user that it created")
	}
	for _, attribute := range pool.SchemaAttributes {
		// The pool itself gives a user the attribute sub.
		if attribute.Required && attribute.Name != "sub" && attributes[attribute.Name] == "" {
			return own, errUnacceptedUser
		}
	}
	own = poolAttribute{importMark, hostedRandom()}
	record := maps.Clone(attributes)
	record["cognito:username"], record["cognito:mfa_enabled"], record[own.Name] = call.user, "false", own.Value
	names := slices.Sorted(maps.Keys(record))
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = record[name]
	}
	var file bytes.Buffer
	if err := csv.NewWriter(&file).WriteAll([][]string{names, values}); err != nil {
		return own, err
	}
	added, err := f.owner.Import(ctx, pool.Id, file.Bytes())
	var uncertain UncertainImport
	switch {
	case errors.As(err, &uncertain):
		return own, unfinished{err, func(ctx context.Context) error {
			// Until the job has ended, the user can still appear.
			if _, err := f.owner.EndImport(ctx, call.pool, uncertain.Job); errors.As(err, new(UncertainImport)) {
				return err
			}
			return f.discard(ctx, call, own)
		}}
	case err == nil && !added:
		err = errUnacceptedUser
	}
	return own, err
}

// unfinished is the failure of a first sign-in that can have left its user.
// Without its identity, that user would block the next sign-in. remove returns
// nil or errReplaced when nothing of this sign-in is left.
type unfinished struct {
	error
	remove func(context.Context) error
}

func (e unfinished) Unwrap() error { return e.error }

// undo removes the user of a failed first sign-in, also if the browser has left.
// The answer to the browser is the failure, or that somebody has replaced or
// removed this user.
func undo(ctx context.Context, failure error, remove func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := remove(ctx)
	switch {
	case err == nil:
		return failure
	case errors.Is(err, errReplaced):
		return err
	default:
		return unfinished{errors.Join(failure, err), remove}
	}
}

// discard removes the user that this sign-in made, and leaves any other one.
func (f *FederatedSignIn) discard(ctx context.Context, call triggerCall, own poolAttribute) error {
	err := f.change(ctx, call, own, func(ctx context.Context, pools ReservedPools, _ *poolUser) error {
		return pools.Pool(ctx, "AdminDeleteUser", map[string]string{"UserPoolId": call.pool, "Username": call.user}, nil)
	})
	if ownerSays(err, "ResourceNotFoundException") { // Somebody has deleted the pool.
		return nil
	}
	return err
}
