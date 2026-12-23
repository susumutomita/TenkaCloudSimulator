package cognitoidp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type federatedUser struct {
	provider, subject string
	attributes        map[string]string
}

type poolAttribute struct{ Name, Value string }

func attributeList(values map[string]string) []poolAttribute {
	list := []poolAttribute{}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if values[name] != "" {
			list = append(list, poolAttribute{name, values[name]})
		}
	}
	return list
}

// poolTriggers names the functions that a federated sign-in runs.
type poolTriggers struct {
	PreSignUp, PostConfirmation, PreAuthentication, PostAuthentication, PreTokenGeneration string
}

// triggers refuses functions whose answers this sign-in cannot apply. It also
// refuses a pool whose owner cannot create a user with the name that Cognito
// gives to a federated user.
func (p userPool) triggers() (poolTriggers, error) {
	if len(p.UsernameAttributes) != 0 {
		return poolTriggers{}, refuse("The user pool uses email addresses or phone numbers as user names, which a delegated sign-in cannot support.")
	}
	if inbound := p.LambdaConfig["InboundFederation"]; inbound != nil && inbound != "" {
		return poolTriggers{}, refuse("The user pool has an inbound federation trigger, which a delegated sign-in cannot apply.")
	}
	function := func(name string) string {
		arn, _ := p.LambdaConfig[name].(string)
		return arn
	}
	generation := function("PreTokenGeneration")
	if config := p.LambdaConfig["PreTokenGenerationConfig"]; config != nil {
		// Cognito keeps both settings equal. The version is in this one.
		versioned, _ := config.(map[string]any)
		arn, _ := versioned["LambdaArn"].(string)
		if versioned["LambdaVersion"] != "V1_0" || arn == "" || generation != "" && generation != arn {
			return poolTriggers{}, refuse("Only version V1_0 of the pre token generation trigger is supported.")
		}
		generation = arn
	}
	return poolTriggers{function("PreSignUp"), function("PostConfirmation"), function("PreAuthentication"), function("PostAuthentication"), generation}, nil
}

// triggerRefusal is a function's decision against a sign-in.
type triggerRefusal struct{ trigger, message string }

// unrecognizable is Cognito's message for an answer without the right shape.
const unrecognizable = "Unrecognizable lambda output"

func (e triggerRefusal) Error() string { return e.trigger + " failed with error " + e.message + "." }

// callback tells the application about the refusal, as Cognito does.
func (e triggerRefusal) callback(query url.Values) (*url.URL, error) {
	target, err := url.Parse(query.Get("redirect_uri"))
	if err != nil {
		return nil, err
	}
	target.RawQuery = url.Values{"error": {"invalid_request"}, "error_description": {e.Error()}, "state": query["state"]}.Encode()
	return target, nil
}

type triggerCall struct {
	pool, client, user string
	attributes         map[string]string
}

// run invokes a trigger whose answer can only allow or refuse the sign-in.
func (f *FederatedSignIn) run(ctx context.Context, function, trigger, source string, call triggerCall, request, response map[string]any) error {
	if function == "" {
		return nil
	}
	_, err := f.ask(ctx, function, trigger, source, call, request, response)
	return err
}

// ask invokes one trigger with the event that Cognito documents for source
// and returns the fields of its answer.
func (f *FederatedSignIn) ask(ctx context.Context, function, trigger, source string, call triggerCall, request, response map[string]any) (map[string]json.RawMessage, error) {
	region, _ := hostedPoolRegion(call.pool)
	request["userAttributes"] = call.attributes
	event, err := json.Marshal(map[string]any{
		"version": "1", "region": region, "userPoolId": call.pool, "userName": call.user, "triggerSource": source,
		"callerContext": map[string]string{"awsSdkVersion": "aws-sdk-unknown-unknown", "clientId": call.client},
		"request":       request, "response": response,
	})
	if err != nil {
		return nil, err
	}
	answer, failed, err := f.owner.Trigger(ctx, function, event)
	if err != nil {
		return nil, err
	}
	if failed {
		var report struct{ ErrorMessage string }
		_ = json.Unmarshal(answer, &report)
		message := report.ErrorMessage
		if len(message) > 512 {
			message = message[:512]
		}
		return nil, triggerRefusal{trigger, strings.ToValidUTF8(message, "")}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(answer, &fields) != nil || fields == nil {
		return nil, triggerRefusal{trigger, unrecognizable}
	}
	return fields, nil
}

type linkedIdentity struct{ UserId, ProviderName string }

type poolUser struct {
	attributes map[string]string
	enabled    bool
}

func (u poolUser) linkedTo(who federatedUser) bool {
	var identities []linkedIdentity
	return json.Unmarshal([]byte(u.attributes["identities"]), &identities) == nil &&
		slices.Contains(identities, linkedIdentity{who.subject, who.provider})
}

// find returns nil when the pool has no such user. An answer that does not
// describe this user completely says nothing about them.
func (f *FederatedSignIn) find(ctx context.Context, pool, name string) (*poolUser, error) {
	var found struct {
		Username       string
		UserAttributes []poolAttribute
		Enabled        *bool
	}
	err := f.owner.Pool(ctx, "AdminGetUser", map[string]string{"UserPoolId": pool, "Username": name}, &found)
	if ownerSays(err, "UserNotFoundException") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	attributes := map[string]string{}
	for _, a := range found.UserAttributes {
		attributes[a.Name] = a.Value
	}
	if found.Username != name || found.Enabled == nil || attributes["sub"] == "" {
		return nil, errors.New("the user pool did not describe the user")
	}
	return &poolUser{attributes, *found.Enabled}, nil
}

// signIn records the user, runs the pool's triggers and returns the callback
// with a code from the owner. One sign-in at a time works on a user. Its turn
// lasts until it has the code, or until nothing is left of a user that it could
// not finish.
func (f *FederatedSignIn) signIn(ctx context.Context, pool userPool, domain string, query url.Values, client poolClient, who federatedUser) (target *url.URL, err error) {
	triggers, err := pool.triggers()
	if err != nil {
		return nil, err
	}
	name := who.provider + "_" + who.subject
	if sensitive := pool.UsernameConfiguration.CaseSensitive; sensitive != nil && !*sensitive {
		name = strings.ToLower(name)
	}
	release, err := f.hold(ctx, pool.Id+" "+name)
	if err != nil {
		return nil, errors.Join(err, refusal{http.StatusServiceUnavailable, "An earlier sign-in of this user has not finished. Retry later."})
	}
	defer func() {
		var open unfinished
		if !errors.As(err, &open) {
			release()
			return
		}
		f.repair.Go(func() {
			defer release()
			Retry(f.repairs, bounded(open.remove))
		})
	}()
	if err := f.admit(ctx, pool, triggers, triggerCall{pool: pool.Id, client: query.Get("client_id"), user: name}, client, who); err != nil {
		return nil, err
	}
	return f.code(ctx, pool.Id, domain, query, name)
}

// admit registers a new user or recognizes a known one, then applies the claims
// of the token trigger.
func (f *FederatedSignIn) admit(ctx context.Context, pool userPool, triggers poolTriggers, call triggerCall, client poolClient, who federatedUser) error {
	user, err := f.find(ctx, call.pool, call.user)
	if err != nil {
		return err
	}
	var now userAttributes
	if user == nil {
		now, err = f.register(ctx, pool, triggers, call, who)
	} else {
		now, err = f.recognize(ctx, triggers, call, who, *user)
	}
	if err != nil {
		return err
	}
	return f.applyClaims(ctx, triggers.PreTokenGeneration, call, client, now)
}

func externalAttributes(values map[string]string) map[string]string {
	result := maps.Clone(values)
	result["cognito:user_status"] = "EXTERNAL_PROVIDER"
	return result
}

// register creates the user of a first sign-in and returns its attributes.
func (f *FederatedSignIn) register(ctx context.Context, pool userPool, triggers poolTriggers, call triggerCall, who federatedUser) (userAttributes, error) {
	call.attributes = maps.Clone(who.attributes)
	call.attributes["cognito:email_alias"], call.attributes["cognito:phone_number_alias"] = "", ""
	err := f.run(ctx, triggers.PreSignUp, "PreSignUp", "PreSignUp_ExternalProvider", call, map[string]any{"validationData": map[string]string{}},
		map[string]any{"autoConfirmUser": false, "autoVerifyEmail": false, "autoVerifyPhone": false})
	if err != nil {
		return userAttributes{}, err
	}
	subject, err := f.create(ctx, pool, triggers.PreSignUp, call, who.attributes)
	if err != nil {
		return userAttributes{}, err
	}
	// The pool shows the user with its identity, or loses the user again.
	var created *poolUser
	if err = f.enroll(ctx, call, who); err == nil {
		created, err = f.find(ctx, call.pool, call.user)
	}
	if err == nil && (created == nil || created.attributes["sub"] != subject || !created.linkedTo(who)) {
		err = errors.New("the user pool did not keep the federated user")
	}
	if err != nil {
		return userAttributes{}, undo(ctx, err, func(ctx context.Context) error { return f.discard(ctx, call, subject) })
	}
	call.attributes = externalAttributes(created.attributes)
	return userAttributes{created.attributes, created.attributes}, f.run(ctx, triggers.PostConfirmation, "PostConfirmation", "PostConfirmation_ConfirmSignUp", call, map[string]any{}, map[string]any{})
}

// enroll adds the user to the group that Cognito gives to the users of a
// provider, and records the identity. The identity comes last: a user who has
// it is a returning one, also if the simulator stops right after it.
func (f *FederatedSignIn) enroll(ctx context.Context, call triggerCall, who federatedUser) error {
	group := map[string]string{"UserPoolId": call.pool, "GroupName": call.pool + "_" + who.provider}
	create := maps.Clone(group)
	create["Description"] = "Autogenerated group for users who sign in using " + who.provider
	if err := f.owner.Pool(ctx, "CreateGroup", create, nil); err != nil && !ownerSays(err, "GroupExistsException") {
		return err
	}
	group["Username"] = call.user
	if err := f.owner.Pool(ctx, "AdminAddUserToGroup", group, nil); err != nil {
		return err
	}
	return f.owner.Pool(ctx, "AdminLinkProviderForUser", map[string]any{
		"UserPoolId":      call.pool,
		"DestinationUser": map[string]string{"ProviderName": "Cognito", "ProviderAttributeValue": call.user},
		"SourceUser":      map[string]string{"ProviderName": who.provider, "ProviderAttributeName": "Cognito_Subject", "ProviderAttributeValue": who.subject},
	}, nil)
}

// recognize lets a known user sign in again and brings the mapped attributes
// up to date. The functions see the values of this assertion, and none that
// the token trigger supplied before.
func (f *FederatedSignIn) recognize(ctx context.Context, triggers poolTriggers, call triggerCall, who federatedUser, user poolUser) (userAttributes, error) {
	if user.attributes["identities"] == "" {
		return userAttributes{}, refuse("The user pool has a user with the name of this federated user, but without its identity. Delete that user if an interrupted first sign-in has left it, and start the sign-in again.")
	}
	if !user.linkedTo(who) {
		return userAttributes{}, refuse("The user pool has another user with the name of this federated user.")
	}
	if !user.enabled {
		return userAttributes{}, refuse("The user is disabled.")
	}
	mapped := maps.Clone(user.attributes)
	now := userAttributes{stored: mapped, own: f.withoutClaims(call, user.attributes)}
	for name, value := range who.attributes {
		if value == "" {
			delete(mapped, name)
			delete(now.own, name)
		} else {
			mapped[name], now.own[name] = value, value
		}
	}
	call.attributes = externalAttributes(now.own)
	err := f.run(ctx, triggers.PreAuthentication, "PreAuthentication", "PreAuthentication_Authentication", call, map[string]any{"validationData": map[string]string{}}, map[string]any{})
	if err != nil {
		return userAttributes{}, err
	}
	err = f.change(ctx, call, user.attributes, mapped)
	if ownerSays(err, "InvalidParameterException") {
		return userAttributes{}, refuse("The user pool did not accept a mapped attribute of the federated user.")
	}
	if err != nil {
		return userAttributes{}, err
	}
	return now, f.run(ctx, triggers.PostAuthentication, "PostAuthentication", "PostAuthentication_Authentication", call, map[string]any{"newDeviceUsed": false}, map[string]any{})
}

// change makes the pool store the attributes of after instead of before.
func (f *FederatedSignIn) change(ctx context.Context, call triggerCall, before, after map[string]string) error {
	changed, removed := map[string]string{}, []string{}
	for name, value := range after {
		if before[name] != value {
			changed[name] = value
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			removed = append(removed, name)
		}
	}
	target := map[string]any{"UserPoolId": call.pool, "Username": call.user}
	if len(changed) > 0 {
		update := maps.Clone(target)
		update["UserAttributes"] = attributeList(changed)
		if err := f.owner.Pool(ctx, "AdminUpdateUserAttributes", update, nil); err != nil {
			return err
		}
	}
	if len(removed) == 0 {
		return nil
	}
	slices.Sort(removed)
	target["UserAttributeNames"] = removed
	return f.owner.Pool(ctx, "AdminDeleteUserAttributes", target, nil)
}

// code signs the user in on the owner's page with a password that nobody
// knows. Cognito asks a federated user for no MFA, but the owner's page asks
// every user of a pool that requires it. The requirement is lifted for that
// one request, while no other caller of the simulator reaches the pools.
func (f *FederatedSignIn) code(ctx context.Context, pool, domain string, query url.Values, name string) (target *url.URL, err error) {
	pools, release, err := f.owner.Reserve(ctx)
	if err != nil {
		return nil, err
	}
	var left func(context.Context) error // what is still to put back
	defer func() {
		if left == nil {
			release()
			return
		}
		// Nobody else reaches the pool before that is done.
		f.repair.Go(func() {
			defer release()
			Retry(f.repairs, bounded(left))
		})
	}()
	// Complete the change and its reversal even if the browser leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	// Nobody chose this one-time secret, and its request is signed with SHA-256
	// as every other one. It needs no slow hash.
	once := "Aa1!" + hostedRandom() + hostedRandom()
	if err := pools.Pool(ctx, "AdminSetUserPassword", map[string]any{"UserPoolId": pool, "Username": name, "Password": once, "Permanent": true}, nil); err != nil {
		return nil, err
	}
	undo, err := liftMFA(ctx, pools, pool)
	if undo != nil {
		defer func() {
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if failure := undo(restore, pools, pool); failure != nil {
				left = func(ctx context.Context) error { return undo(ctx, pools, pool) }
				target, err = nil, errors.Join(err, failure)
			}
		}()
	}
	if err != nil {
		return nil, err
	}
	page := maps.Clone(query)
	delete(page, "identity_provider")
	target, err = pools.SignIn(ctx, domain, page, url.Values{"username": {name}, "password": {once}, "signInSubmitButton": {"Sign in"}})
	if err != nil {
		return nil, err
	}
	if !answersSignIn(target, query) {
		return nil, errors.New("the owner's sign-in page returned no code")
	}
	return target, nil
}

// answersSignIn accepts only the registered callback with one code and the
// application's own state. The browser gets the address as it is, so every
// part of it counts, also a part that a lenient reader would skip.
func answersSignIn(target *url.URL, query url.Values) bool {
	callback, err := url.Parse(query.Get("redirect_uri"))
	if err != nil || target == nil {
		return false
	}
	answer, err := url.ParseQuery(target.RawQuery)
	address := *target
	address.RawQuery = ""
	return err == nil && address.String() == callback.String() && len(answer["code"]) == 1 && answer.Get("code") != "" &&
		slices.Equal(answer["state"], query["state"]) && len(answer) == 1+len(query["state"])
}

// PoolMFATag marks a pool whose MFA requirement a sign-in has lifted. If the
// simulator stops in between, the next one restores the requirement. Its value
// is PoolMFAMark.
//
// The mark is the only permission to change the requirement. It is in the pool
// before the requirement is lifted and until it is back. A pool without the
// mark, or with another value, is as its owner wants it. One description shows
// the mark and the mode of the same moment. The owner has no conditional
// change, so a direct writer can still act between the last description and the
// change, and on the other MFA settings since they were read right before it.
const (
	PoolMFATag  = "tenka:mfa-required"
	PoolMFAMark = "true"
)

// Retry repeats an attempt until it succeeds or ctx ends. The attempt limits
// the time of its own steps.
func Retry(ctx context.Context, attempt func(context.Context) error) {
	for wait := 250 * time.Millisecond; ctx.Err() == nil; wait = min(2*wait, 10*time.Second) {
		if attempt(ctx) == nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// bounded gives each run of a repair of one user or pool a minute.
func bounded(attempt func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return attempt(ctx)
	}
}

type poolMFA map[string]any

func readMFA(ctx context.Context, pools ReservedPools, pool string) (poolMFA, error) {
	config := poolMFA{}
	err := pools.Pool(ctx, "GetUserPoolMfaConfig", map[string]string{"UserPoolId": pool}, &config)
	return config, err
}

func (c poolMFA) apply(ctx context.Context, pools ReservedPools, pool, mode string) error {
	input := maps.Clone(c)
	input["UserPoolId"], input["MfaConfiguration"] = pool, mode
	return pools.Pool(ctx, "SetUserPoolMfaConfig", input, nil)
}

// poolMark is what one description of a pool shows: the value of PoolMFATag,
// if present, and the MFA mode.
type poolMark struct {
	arn, mode, value string
	present          bool
}

func (m poolMark) lifted() bool { return m.present && m.value == PoolMFAMark }

func readMark(ctx context.Context, pools ReservedPools, pool string) (poolMark, error) {
	var described struct {
		UserPool struct {
			Id, Arn, MfaConfiguration string
			UserPoolTags              map[string]string
		}
	}
	if err := pools.Pool(ctx, "DescribeUserPool", map[string]string{"UserPoolId": pool}, &described); err != nil {
		return poolMark{}, err
	}
	found := described.UserPool
	if found.Id != pool || found.Arn == "" || !slices.Contains([]string{"ON", "OPTIONAL", "OFF"}, found.MfaConfiguration) {
		return poolMark{}, errors.New("the owner did not describe the user pool")
	}
	value, present := found.UserPoolTags[PoolMFATag]
	return poolMark{found.Arn, found.MfaConfiguration, value, present}, nil
}

// liftMFA makes MFA optional in a pool that requires it. undo puts back what
// it has changed, also after an error; it is nil if there is nothing to put
// back. Until the lift is sent, that is only the mark.
func liftMFA(ctx context.Context, pools ReservedPools, pool string) (undo func(context.Context, ReservedPools, string) error, err error) {
	mark, err := readMark(ctx, pools, pool)
	if mark.mode != "ON" { // It has no mode if it was not read.
		return nil, err
	}
	if mark.present && !mark.lifted() {
		return nil, Conflict("The user pool has the tag " + PoolMFATag + " with a value that Tenka does not use. Remove the tag and start the sign-in again.")
	}
	if err := pools.Pool(ctx, "TagResource", map[string]any{"ResourceArn": mark.arn, "Tags": map[string]string{PoolMFATag: PoolMFAMark}}, nil); err != nil {
		return removeMark, err
	}
	// The pool can have changed while it got its mark.
	config, err := readMFA(ctx, pools, pool)
	if err != nil {
		return removeMark, err
	}
	if mark, err = readMark(ctx, pools, pool); mark.mode != "ON" {
		return removeMark, err
	}
	// Without the mark, nobody would restore the requirement after a crash.
	if !mark.lifted() || config["MfaConfiguration"] != mark.mode {
		return removeMark, errors.New("the user pool changed while it got the mark of its MFA requirement")
	}
	return RestoreMFA, config.apply(ctx, pools, pool, "OPTIONAL")
}

// RestoreMFA makes MFA required again in a pool that carries the mark, and
// removes the mark. A pool that no longer allows MFA keeps that setting.
func RestoreMFA(ctx context.Context, pools ReservedPools, pool string) error {
	return settleMark(ctx, pools, pool, true)
}

// removeMark removes the mark of a pool whose requirement was not lifted.
func removeMark(ctx context.Context, pools ReservedPools, pool string) error {
	return settleMark(ctx, pools, pool, false)
}

// settleMark brings a marked pool to its end without the mark. A description
// of the pool precedes each change. Only one that shows no mark, or a pool that
// is gone, ends without an error.
func settleMark(ctx context.Context, pools ReservedPools, pool string, require bool) error {
	for range 3 { // Restore the requirement, remove the mark, confirm.
		mark, err := readMark(ctx, pools, pool)
		if ownerSays(err, "ResourceNotFoundException") || err == nil && !mark.lifted() {
			return nil
		}
		if err != nil {
			return err
		}
		if !require || mark.mode != "OPTIONAL" {
			if err := pools.Pool(ctx, "UntagResource", map[string]any{"ResourceArn": mark.arn, "TagKeys": []string{PoolMFATag}}, nil); err != nil {
				return err
			}
			continue
		}
		config, err := readMFA(ctx, pools, pool)
		if err != nil {
			return err
		}
		again, err := readMark(ctx, pools, pool)
		if err != nil {
			return err
		}
		if again != mark || config["MfaConfiguration"] != mark.mode {
			continue // The pool changed during the look, so look again.
		}
		if err := config.apply(ctx, pools, pool, "ON"); err != nil {
			return err
		}
	}
	return errors.New("the user pool did not keep the end of its lifted MFA requirement")
}
