package cognitoidp

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// listedUser is a user in the list of a pool.
type listedUser struct {
	Username, UserStatus string
	Enabled              bool
	UserCreateDate       float64
	Attributes           []poolAttribute
}

func (u listedUser) described() poolUser {
	attributes := map[string]string{}
	for _, a := range u.Attributes {
		attributes[a.Name] = a.Value
	}
	return poolUser{u.Username, attributes, u.Enabled}
}

func listUsers(ctx context.Context, pools poolCaller, pool string) (users []listedUser, err error) {
	input := map[string]any{"UserPoolId": pool}
	for {
		var page struct {
			Users           []listedUser
			PaginationToken string
		}
		if err := pools.Pool(ctx, "ListUsers", input, &page); err != nil {
			return nil, err
		}
		users = append(users, page.Users...)
		if page.PaginationToken == "" {
			return users, nil
		}
		if page.PaginationToken == input["PaginationToken"] {
			return nil, errors.New("the user pool repeated a page of its users")
		}
		input["PaginationToken"] = page.PaginationToken
	}
}

// holder names the user to whom somebody has linked the identity with
// AdminLinkProviderForUser. Cognito signs that user in and makes no other one.
// The AWS Emulator also finds that user by the name of the identity.
func holder(users []listedUser, who federatedUser) string {
	for _, u := range users {
		if u.described().linkedTo(who) {
			return u.Username
		}
	}
	return ""
}

// linkedUser waits for the turn of the user to whom the identity is linked, and
// returns that user as they are then.
func (f *FederatedSignIn) linkedUser(ctx context.Context, turn *turn, call triggerCall, who federatedUser) (*poolUser, error) {
	if err := turn.take(ctx, call.user); err != nil {
		return nil, err
	}
	user, err := findUser(ctx, f.owner, call.pool, call.user)
	if err == nil && (user == nil || user.name != call.user || !user.linkedTo(who)) {
		err = errReplaced
	}
	return user, err
}

// invitation is the user whom an administrator has created last for the
// verified address of who, and who has not signed in yet. Nobody has chosen a
// password for them, so none gets lost.
func invitation(users []listedUser, who federatedUser) (invited *listedUser) {
	address := who.attributes["email"]
	for i, u := range users {
		user := u.described()
		if address != "" && u.UserStatus == "FORCE_CHANGE_PASSWORD" && user.enabled && user.attributes["sub"] != "" && user.attributes["identities"] == "" &&
			user.attributes["email_verified"] == "true" && strings.EqualFold(user.attributes["email"], address) &&
			(invited == nil || u.UserCreateDate >= invited.UserCreateDate) {
			invited = &users[i]
		}
	}
	return invited
}

// Link is an identity that a sign-in has linked to an invited user.
type Link struct{ Pool, User, Provider string }

// LinkInvited lets a first sign-in link its identity to the user whom an
// administrator has invited with the same verified address, if the provider
// speaks for that address. Cognito does so only if somebody calls
// AdminLinkProviderForUser. So report must tell the operator. The PreSignUp
// trigger decides before. Call it before the first sign-in.
func (f *FederatedSignIn) LinkInvited(report func(Link)) { f.linked = report }

// awaited returns the invited user of an identity whose own user, if there is
// one, is older than the invitation.
func (f *FederatedSignIn) awaited(users []listedUser, who federatedUser, name string) *listedUser {
	if f.linked == nil {
		return nil
	}
	invited := invitation(users, who)
	for _, u := range users {
		if invited != nil && u.Username == name && (u.UserCreateDate >= invited.UserCreateDate || !u.described().linkedTo(who)) {
			return nil
		}
	}
	return invited
}

// stillAwaited waits until no other sign-in works on the invited user, and then
// returns them if nobody has taken the invitation. Otherwise the identity keeps
// its own user.
func (f *FederatedSignIn) stillAwaited(ctx context.Context, turn *turn, call triggerCall, who federatedUser, name string) (*listedUser, error) {
	if err := turn.take(ctx, name); err != nil {
		return nil, err
	}
	users, err := listUsers(ctx, f.owner, call.pool)
	if err != nil {
		return nil, err
	}
	invited := f.awaited(users, who, call.user)
	if invited != nil && invited.Username != name {
		return nil, errReplaced
	}
	return invited, nil
}

// speaksFor reports whether the provider of an identity can vouch for its
// address: it is the only provider of the pool, or one of its identifiers is the
// domain of the address. Otherwise the provider of one customer could take the
// user whom the administrator has invited for another customer.
func (f *FederatedSignIn) speaksFor(ctx context.Context, pool string, who federatedUser) (bool, error) {
	var listed struct {
		Providers []struct{ ProviderName string }
		NextToken string
	}
	if err := f.owner.Pool(ctx, "ListIdentityProviders", map[string]any{"UserPoolId": pool, "MaxResults": 2}, &listed); err != nil {
		return false, err
	}
	if len(listed.Providers) == 1 && listed.Providers[0].ProviderName == who.provider && listed.NextToken == "" {
		return true, nil
	}
	provider, err := findProvider(ctx, f.owner, pool, who.provider)
	_, domain, _ := strings.Cut(who.attributes["email"], "@")
	return domain != "" && slices.ContainsFunc(provider.IdpIdentifiers, func(id string) bool { return strings.EqualFold(id, domain) }), err
}

// accept links the identity to an invited user after the PreSignUp trigger has
// allowed the sign-up. The user of an earlier sign-in with this identity goes
// first, because Cognito does not merge two users.
func (f *FederatedSignIn) accept(ctx context.Context, triggers poolTriggers, call triggerCall, who federatedUser, invited listedUser, registered *poolUser) (now triggerCall, user *poolUser, err error) {
	if err := f.allowSignUp(ctx, triggers.PreSignUp, call, who); err != nil {
		return call, nil, err
	}
	if registered != nil {
		if err := f.discard(ctx, call, poolAttribute{"sub", registered.attributes["sub"]}); err != nil {
			return call, nil, err
		}
	}
	call.user = invited.Username
	own := poolAttribute{"sub", invited.described().attributes["sub"]}
	err = f.change(ctx, call, own, func(ctx context.Context, pools ReservedPools, current *poolUser) error {
		if current.attributes["identities"] != "" {
			return errReplaced
		}
		if err := link(ctx, pools, call, who); err != nil {
			return err
		}
		if user, err = ownUser(ctx, pools, call, own); err == nil && !user.linkedTo(who) {
			err = errors.New("the user pool did not keep the identity of the federated user")
		}
		return err
	})
	if err == nil {
		f.linked(Link{call.pool, call.user, who.provider})
	}
	return call, user, err
}
