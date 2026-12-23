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
//
// create returns the user's sub. Only an answer to this sign-in's own request
// proves that it made a user: the one that names the sub, or the result of its
// import job and the look at the user that follows at once. A user that is there
// after a lost answer can be somebody else's. It stays, and the next sign-in
// reports it.
func (f *FederatedSignIn) create(ctx context.Context, pool userPool, trigger string, call triggerCall, attributes map[string]string) (subject string, err error) {
	// The proof must not get lost because the browser leaves.
	detached := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	}
	if trigger == "" {
		var created struct {
			User struct{ Attributes []poolAttribute }
		}
		ctx, cancel := detached()
		defer cancel()
		err := f.owner.Pool(ctx, "AdminCreateUser", map[string]any{"UserPoolId": pool.Id, "Username": call.user, "MessageAction": "SUPPRESS", "UserAttributes": attributeList(attributes)}, &created)
		if ownerSays(err, "InvalidParameterException") {
			return "", errUnacceptedUser
		}
		if err != nil {
			return "", err
		}
		for _, attribute := range created.User.Attributes {
			if attribute.Name == "sub" {
				subject = attribute.Value
			}
		}
		if subject == "" {
			return "", errors.New("the user pool did not identify the user that it created")
		}
		return subject, nil
	}
	for _, attribute := range pool.SchemaAttributes {
		// The pool itself gives a user the attribute sub.
		if attribute.Required && attribute.Name != "sub" && attributes[attribute.Name] == "" {
			return "", errUnacceptedUser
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
		return "", err
	}
	added, err := f.owner.Import(ctx, pool.Id, file.Bytes())
	var uncertain UncertainImport
	switch {
	case errors.As(err, &uncertain):
		return "", unfinished{err, f.discardImport(call, uncertain.Job)}
	case err != nil:
		return "", err
	case !added:
		return "", errUnacceptedUser
	}
	look, cancel := detached()
	defer cancel()
	if subject, err = f.subject(look, call); err == nil && subject == "" {
		err = errors.New("the user pool did not keep the imported user")
	}
	return subject, err
}

// unfinished is the failure of a first sign-in that can have left its user.
// Without its identity, that user would block the next sign-in. remove returns
// nil when nothing of this sign-in is left.
type unfinished struct {
	error
	remove func(context.Context) error
}

func (e unfinished) Unwrap() error { return e.error }

// undo removes the user of a failed first sign-in, also if the browser has left.
func undo(ctx context.Context, failure error, remove func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := remove(ctx); err != nil {
		return unfinished{errors.Join(failure, err), remove}
	}
	return failure
}

// discard removes the user that this sign-in made. Its name proves nothing,
// because somebody else can have replaced it: only its sub does.
func (f *FederatedSignIn) discard(ctx context.Context, call triggerCall, subject string) error {
	current, err := f.subject(ctx, call)
	if err != nil || current != subject {
		return err
	}
	err = f.owner.Pool(ctx, "AdminDeleteUser", map[string]string{"UserPoolId": call.pool, "Username": call.user}, nil)
	if ownerSays(err, "UserNotFoundException") {
		return nil
	}
	return err
}

// discardImport removes the user of an import whose job can still run. It
// finds the sub as create does.
func (f *FederatedSignIn) discardImport(call triggerCall, job string) func(context.Context) error {
	subject := ""
	return func(ctx context.Context) error {
		if subject == "" {
			added, err := f.owner.EndImport(ctx, call.pool, job)
			var uncertain UncertainImport
			if errors.As(err, &uncertain) {
				return err
			}
			if added {
				// A look that fails is not repeated: a later one could show
				// somebody else's user.
				subject, _ = f.subject(ctx, call)
			}
			if subject == "" {
				return nil // Nobody can tell whose user has this name now.
			}
		}
		return f.discard(ctx, call, subject)
	}
}

// subject returns the sub of the user, or nothing if there is no such user.
func (f *FederatedSignIn) subject(ctx context.Context, call triggerCall) (string, error) {
	user, err := f.find(ctx, call.pool, call.user)
	if ownerSays(err, "ResourceNotFoundException") { // Somebody has deleted the pool.
		return "", nil
	}
	if err != nil || user == nil {
		return "", err
	}
	return user.attributes["sub"], nil
}
