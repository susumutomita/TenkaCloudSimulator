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
// a user without a required attribute. create returns the user's sub.
func (f *FederatedSignIn) create(ctx context.Context, pool userPool, trigger string, call triggerCall, attributes map[string]string) (subject string, err error) {
	start := time.Now()
	if trigger == "" {
		var created struct {
			User struct{ Attributes []poolAttribute }
		}
		err := f.owner.Pool(ctx, "AdminCreateUser", map[string]any{"UserPoolId": pool.Id, "Username": call.user, "MessageAction": "SUPPRESS", "UserAttributes": attributeList(attributes)}, &created)
		var refused OwnerFailure
		switch {
		case ownerSays(err, "InvalidParameterException"):
			return "", errUnacceptedUser
		case errors.As(err, &refused) && refused.Code != "InternalErrorException":
			return "", err
		case err != nil:
			return "", errors.Join(err, f.discard(ctx, call, "", start))
		}
		for _, attribute := range created.User.Attributes {
			if attribute.Name == "sub" {
				subject = attribute.Value
			}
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
	accepted, err := f.owner.Import(ctx, pool.Id, file.Bytes())
	var uncertain UncertainImport
	if errors.As(err, &uncertain) {
		return "", errors.Join(err, f.discard(ctx, call, "", start))
	}
	if err != nil {
		return "", err
	}
	if !accepted {
		return "", errUnacceptedUser
	}
	user, err := f.find(ctx, call.pool, call.user)
	if err != nil || user == nil {
		return "", errors.Join(err, errors.New("the user pool did not keep the imported user"), f.discard(ctx, call, "", start))
	}
	return user.attributes["sub"], nil
}

// discard removes the user of an unfinished first sign-in. Without its
// identity the user would look like one of the pool's own and block the next
// attempt. A user of somebody else stays: subject is the sub of this
// attempt's user. If it is unknown, the user must be newer than start and
// have no identity.
func (f *FederatedSignIn) discard(ctx context.Context, call triggerCall, subject string, start time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	user, err := f.find(ctx, call.pool, call.user)
	if err != nil || user == nil {
		return err
	}
	if subject != "" && user.attributes["sub"] != subject ||
		subject == "" && (user.attributes["identities"] != "" || user.created != 0 && user.created < float64(start.Unix())) {
		return nil
	}
	return f.owner.Pool(ctx, "AdminDeleteUser", map[string]string{"UserPoolId": call.pool, "Username": call.user}, nil)
}
