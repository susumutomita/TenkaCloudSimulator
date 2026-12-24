package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	settingKeyFile    = "settings.key"
	settingKeyMark    = "TCSIM-SETTINGS-KEY-1\x00"
	settingSuffix     = ".setting"
	settingFileLimit  = 1 << 20
	settingCall       = 10 * time.Second
	settingChange     = time.Minute // with every wait, because others wait for it
	settingPause      = time.Minute // between two late attempts
	shieldTarget      = "AWSShield_20160616."
	shieldRegion      = "us-east-1" // Shield is a global service.
	defaultSSMKeyName = "alias/aws/ssm"
)

// Tests shorten these times.
var (
	settingWait  = 20 * time.Second // for the settings at the start
	settingRetry = time.Second
)

// setting is one thing that somebody sets once in an AWS account.
type setting struct {
	Service string
	Region  string
	Name    string `json:",omitempty"`
	// Parameter is the input that creates a Systems Manager parameter.
	Parameter map[string]any `json:",omitempty"`
}

func (s setting) id() string {
	digest := sha256.Sum256([]byte(s.Service + "\x00" + s.Region + "\x00" + s.Name))
	return hex.EncodeToString(digest[:])
}

// named reports whether a request means this parameter by its name or its ARN.
func (s setting) named(name string) bool {
	return name == s.Name || strings.HasSuffix(name, ":parameter/"+strings.TrimPrefix(s.Name, "/"))
}

// String leaves the value out, so that no message can show it.
func (s setting) String() string {
	if s.Service == "shield" {
		return "the Shield Advanced subscription"
	}
	return fmt.Sprintf("the parameter %q in %s", s.Name, s.Region)
}

// settingFiles holds each setting in an encrypted file. The key is in the same
// private directory. It protects a copy of the files without the key.
type settingFiles struct {
	root   *os.Root
	sealer cipher.AEAD
}

func openSettingFiles(support *os.Root) (*settingFiles, error) {
	key, err := settingKey(support)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	sealer, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	root, err := subdirectory(support, "settings")
	if err != nil {
		return nil, err
	}
	return &settingFiles{root, sealer}, nil
}

func settingKey(root *os.Root) ([]byte, error) {
	const size = len(settingKeyMark) + 32
	data, err := root.ReadFile(settingKeyFile)
	if errors.Is(err, os.ErrNotExist) {
		data = make([]byte, size)
		copy(data, settingKeyMark)
		_, _ = rand.Read(data[len(settingKeyMark):])
		if err := replaceFile(root, settingKeyFile, data); err != nil {
			return nil, fmt.Errorf("--aws-support-dir: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("--aws-support-dir: %w", err)
	}
	if len(data) != size || !strings.HasPrefix(string(data), settingKeyMark) {
		return nil, errors.New("--aws-support-dir has a damaged " + settingKeyFile)
	}
	return data[len(settingKeyMark):], nil
}

// replaceFile leaves the old content or the new one, even if the process ends.
func replaceFile(root *os.Root, name string, data []byte) error {
	part := name + ".part"
	if err := root.WriteFile(part, data, 0o600); err != nil {
		return err
	}
	return root.Rename(part, name)
}

func (f *settingFiles) write(s setting) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	name := s.id() + settingSuffix
	sealed := f.sealer.Seal(nil, nil, data, []byte(name))
	if len(sealed) > settingFileLimit {
		return errors.New("it is larger than 1 MiB") // read would refuse the file.
	}
	return replaceFile(f.root, name, sealed)
}

func (f *settingFiles) remove(s setting) error {
	if err := f.root.Remove(s.id() + settingSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// read returns every setting. One that it cannot read stops the start: a value
// that somebody has set must not disappear unnoticed.
func (f *settingFiles) read() (map[string]setting, error) {
	directory, err := f.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	names, err := directory.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	settings := map[string]setting{}
	for _, name := range names {
		if !strings.HasSuffix(name, settingSuffix) {
			continue
		}
		damaged := fmt.Errorf("--aws-support-dir has a setting that %s does not open: settings/%s. Restore the key, or delete the file and set the value again", settingKeyFile, name)
		info, err := f.root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() > settingFileLimit {
			return nil, damaged
		}
		sealed, err := f.root.ReadFile(name)
		if err != nil {
			return nil, damaged
		}
		data, err := f.sealer.Open(nil, nil, sealed, []byte(name))
		var s setting
		if err != nil || json.Unmarshal(data, &s) != nil || s.id()+settingSuffix != name {
			return nil, damaged
		}
		settings[s.id()] = s
	}
	return settings, nil
}

// keptSettings gives the AWS Emulator the settings of earlier starts. The
// emulator loses everything when it ends, but an AWS account does not. It reads
// each setting back from the emulator after a change, so that what it keeps is
// what the emulator accepted.
type keptSettings struct {
	emulator *localEmulator
	files    *settingFiles
	stop     context.CancelFunc
	restored chan struct{} // closed when no request waits for a setting any more
	hurry    chan struct{} // asks for the next round now
	workers  sync.WaitGroup

	gate sync.Mutex
	away chan struct{} // closed after a round that did not reach the emulator

	turn    chan struct{} // full while a setting is read and written
	kept    map[string]setting
	lacking map[string]lack // the kept ones that the emulator does not have
	// yields lets the operator's first PutParameter take the place of a parameter
	// that only an earlier start has set, even without Overwrite. returned has
	// these parameters until something changes them.
	yields   bool
	returned map[string]bool
	// The values that the emulator can have got after the copy, because nobody
	// could read them back.
	unread map[string][]string
}

// lack says why the emulator does not have a kept setting.
type lack int

const (
	lackOwed    lack = iota + 1 // The simulator still tries to give it.
	lackRefused                 // The emulator refuses it, or has another value under this name.
)

// keepSettings returns the settings of earlier starts to the AWS Emulator and
// keeps the ones that the operator adds.
func (r *ServiceRoutes) keepSettings(support *Support) error {
	kept, err := support.settings.read()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	s := &keptSettings{emulator: r.emulator, files: support.settings, stop: stop, restored: make(chan struct{}), hurry: make(chan struct{}, 1), away: make(chan struct{}), turn: make(chan struct{}, 1), kept: kept, lacking: map[string]lack{}, yields: support.yields, returned: map[string]bool{}, unread: map[string][]string{}}
	r.settings = s
	// A policy can have given a service to Tenka since the last start.
	pending := slices.SortedFunc(func(yield func(setting) bool) {
		for _, one := range kept {
			if r.delegated(one.Service) && !yield(one) {
				return
			}
		}
	}, func(a, b setting) int { return cmp.Compare(a.id(), b.id()) })
	for _, one := range pending {
		s.lacking[one.id()] = lackOwed
	}
	s.workers.Go(func() { s.restore(ctx, pending) })
	return nil
}

func (k *keptSettings) close() {
	if k != nil {
		k.stop()
		k.workers.Wait()
	}
}

// restore gives the emulator every setting that it takes. Requests wait for that
// until an emulator that answers has had its time. The attempts go on after that,
// because a kept setting that is missing is a fault that nobody sees.
func (k *keptSettings) restore(ctx context.Context, pending []setting) {
	release := sync.OnceFunc(func() { close(k.restored) })
	defer release()
	var since time.Time // the first of the last answers without a gap
	late, pause := false, settingRetry
	for {
		reached, last := true, !late && !since.IsZero() && time.Since(since) >= settingWait
		pending = slices.DeleteFunc(pending, func(s setting) bool {
			if !reached {
				return false
			}
			err := k.add(ctx, s)
			var failure emulatorFailure
			reached = err == nil || errors.As(err, &failure)
			if last && reached && err != nil {
				log.Printf("the AWS Emulator does not take %v of an earlier start yet: %v. The simulator keeps trying", s, publicFailure(err))
			}
			return err == nil
		})
		if len(pending) == 0 {
			return
		}
		var hurry <-chan struct{}
		switch {
		case !reached: // An emulator that starts later still gets all its time.
			since, hurry = time.Time{}, k.hurry
			k.gate.Lock()
			close(k.away)
			k.away = make(chan struct{})
			k.gate.Unlock()
		case since.IsZero():
			since = time.Now()
		case last:
			late = true
			release()
		}
		if late {
			pause = min(2*pause, settingPause)
		}
		select {
		case <-ctx.Done():
			return
		case <-hurry:
		case <-time.After(pause):
		}
	}
}

// add creates one setting that the emulator still lacks. A request can have
// changed or deleted the setting since the start.
func (k *keptSettings) add(ctx context.Context, s setting) error {
	ctx, cancel := context.WithTimeout(ctx, settingCall)
	defer cancel()
	if err := k.enter(ctx); err != nil {
		return err
	}
	defer k.leave()
	id := s.id()
	if k.lacking[id] != lackOwed {
		return nil
	}
	s = k.kept[id]
	err := k.give(ctx, s)
	switch {
	case err == nil:
		delete(k.lacking, id)
		k.returned[id] = s.Service == "ssm"
	case err == errPresentSetting || final(err):
		k.refuse(s, err)
	default:
		return err
	}
	return nil
}

var errPresentSetting = errors.New("the AWS Emulator has another one with this name")

// give creates a setting in the emulator, but never replaces one. What the
// emulator has already is this setting only if it has the same value, or one that
// went through the simulator. A program that calls the emulator directly can have
// created or changed the parameter, and nobody knows whether the emulator had
// lost it before.
func (k *keptSettings) give(ctx context.Context, s setting) error {
	operation, input := shieldTarget+"CreateSubscription", map[string]any{}
	if s.Service == "ssm" {
		operation, input = "PutParameter", s.Parameter
	}
	err := k.emulator.jsonCall(ctx, s.Region, s.Service, cognitoMedia, operation, input, nil)
	var failure emulatorFailure
	if !errors.As(err, &failure) || failure.code != "ParameterAlreadyExists" && failure.code != "ResourceAlreadyExistsException" {
		return err
	}
	if s.Service != "ssm" {
		return nil // A subscription has no value.
	}
	var present struct{ Parameter struct{ Value string } }
	if err := k.emulator.jsonCall(ctx, s.Region, s.Service, cognitoMedia, "GetParameter", map[string]any{"Name": s.Name, "WithDecryption": true}, &present); err != nil {
		return err
	}
	if value := present.Parameter.Value; value != s.Parameter["Value"] && !slices.Contains(k.unread[s.id()], value) {
		return errPresentSetting
	}
	return nil
}

// final reports whether the emulator refuses a setting itself, so that another
// attempt has the same end.
func final(err error) bool {
	var failure emulatorFailure
	return errors.As(err, &failure) && failure.status < http.StatusInternalServerError && failure.status != http.StatusTooManyRequests && !strings.Contains(failure.code, "Throttl") && failure.code != "TooManyUpdates"
}

func (k *keptSettings) refuse(s setting, err error) {
	k.lacking[s.id()] = lackRefused
	log.Printf("the AWS Emulator does not take %v of an earlier start: %v", s, publicFailure(err))
}

// ensure gives the emulator the settings that somebody is about to change. It
// can have lost them, for example in a start of its own. Without them, a role
// that creates a parameter only if it is missing would replace the operator's
// value. The result has the settings that the request then really changes.
func (k *keptSettings) ensure(ctx context.Context, settings []setting) ([]setting, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settingCall)
	defer cancel()
	var present []setting
	for _, s := range settings {
		if k.lacking[s.id()] == lackRefused {
			continue
		}
		err := k.give(ctx, s)
		switch {
		case err == nil:
			delete(k.lacking, s.id())
			present = append(present, s)
		case err == errPresentSetting || final(err):
			k.refuse(s, err)
		default:
			return nil, err
		}
	}
	return present, nil
}

// enter waits for whoever reads and writes a setting. The emulator can take long
// for a change, and the end of the simulator must not wait for it.
func (k *keptSettings) enter(ctx context.Context) error {
	select {
	case k.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (k *keptSettings) leave() { <-k.turn }

// wait gives a request the settings of earlier starts. If the emulator cannot be
// reached, the request goes on at once and tells so itself.
func (k *keptSettings) wait(ctx context.Context) {
	if k == nil {
		return
	}
	k.gate.Lock()
	away := k.away
	k.gate.Unlock()
	select {
	case <-k.restored:
		return
	case k.hurry <- struct{}{}:
	default:
	}
	limit := time.NewTimer(settingWait)
	defer limit.Stop()
	select {
	case <-k.restored:
	case <-away:
	case <-limit.C:
	case <-ctx.Done():
	}
}

var settingChanges = map[string][]string{
	"ssm":    {routeTargets["ssm"] + "PutParameter", routeTargets["ssm"] + "DeleteParameter", routeTargets["ssm"] + "DeleteParameters", routeTargets["ssm"] + "AddTagsToResource", routeTargets["ssm"] + "RemoveTagsFromResource"},
	"shield": {shieldTarget + "CreateSubscription", shieldTarget + "DeleteSubscription"},
}

// changedBy reports whether a request can change a setting that is kept.
func (k *keptSettings) changedBy(service, target string) bool {
	return k != nil && slices.Contains(settingChanges[service], target)
}

// lifetime limits a request. A change of a setting goes on when its caller
// leaves: the emulator could finish it after the read of its copy.
func (k *keptSettings) lifetime(r *http.Request, service string, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx := r.Context()
	if k.changedBy(service, r.Header.Get("X-Amz-Target")) {
		ctx, limit = context.WithoutCancel(ctx), min(limit, settingChange)
	}
	return context.WithTimeout(ctx, limit)
}

// through sends a request once the emulator has the settings of earlier starts.
// A change waits for them without its caller, too: it would take the place of
// a setting that is still missing.
func (k *keptSettings) through(ctx context.Context, s sdkSignature, target string, body []byte, send func() (*http.Response, error)) (*http.Response, error) {
	if !k.changedBy(s.service, target) {
		k.wait(ctx)
		return send()
	}
	k.wait(context.WithoutCancel(ctx))
	return k.change(ctx, s, target, body, send)
}

// change has the settings for itself until the copy is right, so neither a
// restoration nor another change comes in between. Only an operator who sets or
// deletes a setting decides about it without the kept one.
func (k *keptSettings) change(ctx context.Context, s sdkSignature, target string, body []byte, send func() (*http.Response, error)) (*http.Response, error) {
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayDeadline)
	defer cancel()
	if err := k.enter(wait); err != nil {
		return nil, err
	}
	defer k.leave()
	old, replaces := k.giveWay(wait, s, target, body)
	changed, created, outcome := k.meant(s, target, body)
	if !outcome.operator || strings.Contains(target, "Tags") {
		var err error
		if changed, err = k.ensure(ctx, changed); err != nil {
			return nil, err
		}
	}
	if outcome.operator && !outcome.deletion && created != nil {
		changed = append(changed, *created)
	}
	resp, err := send()
	if err == nil {
		outcome.status = resp.StatusCode
	}
	if replaces && outcome.status != http.StatusOK {
		// If the new value has arrived although the answer is lost, the emulator
		// refuses the old one. A client repeats such a request by itself.
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), settingCall) // The request can have taken longer than wait.
		if err := k.emulator.jsonCall(back, old.Region, old.Service, cognitoMedia, "PutParameter", old.Parameter, nil); err != nil {
			log.Printf("%v did not come back after a request to replace it: %v", old, publicFailure(err))
		}
		cancel()
	}
	if outcome.status == http.StatusOK && !strings.Contains(target, "Tags") {
		for _, one := range changed {
			if !outcome.deletion || outcome.deleted(one) {
				delete(k.returned, one.id())
			}
		}
	}
	k.follow(ctx, changed, outcome)
	return resp, err
}

// giveWay removes a parameter of an earlier start before the operator creates it
// again. See returned. The caller has entered.
func (k *keptSettings) giveWay(ctx context.Context, s sdkSignature, target string, body []byte) (old setting, removed bool) {
	var input struct {
		Name      string
		Overwrite bool
	}
	if !k.yields || s.key != "TCSIMOPERATOR" || s.service != "ssm" || !strings.HasSuffix(target, ".PutParameter") || json.Unmarshal(body, &input) != nil {
		return setting{}, false
	}
	id := setting{Service: "ssm", Region: s.region, Name: input.Name}.id()
	old, kept := k.kept[id]
	if !k.returned[id] || !kept {
		return setting{}, false
	}
	return old, !input.Overwrite && k.emulator.jsonCall(ctx, s.region, "ssm", cognitoMedia, "DeleteParameter", map[string]any{"Name": input.Name}, nil) == nil
}

// settingOutcome is what a request did to its settings.
type settingOutcome struct {
	operator, deletion bool
	names              []string // as the request has them
	value              string   // that it sets, if any
	status             int      // 0 if the answer is lost, because the change can have happened
}

// deleted reports whether the answer alone shows that a setting is gone. The
// deletion of several parameters also succeeds if it does not take a name, such
// as an ARN. The subscription has the empty name of a request without one.
func (o settingOutcome) deleted(s setting) bool {
	return o.deletion && o.status == http.StatusOK && slices.Contains(o.names, s.Name)
}

// meant returns the kept settings that a request names, because the emulator can
// lack another one that nobody has deleted. If the request creates a setting that
// is not kept yet, created is that one. The outcome has what is known before the
// answer. A role that only creates a missing parameter sets no value: the emulator
// has the kept one.
func (k *keptSettings) meant(s sdkSignature, target string, body []byte) (kept []setting, created *setting, o settingOutcome) {
	o = settingOutcome{operator: s.key == "TCSIMOPERATOR", deletion: strings.Contains(target, ".Delete")}
	var input struct {
		Name, Value, ResourceId, ResourceType string
		Names                                 []string
		Overwrite                             bool
	}
	if s.service == "ssm" && json.Unmarshal(body, &input) != nil {
		return nil, nil, o
	}
	o.names = append(input.Names, input.Name)
	if input.ResourceType == "Parameter" {
		o.names = append(o.names, input.ResourceId)
	}
	for _, one := range k.kept {
		if one.Service == s.service && (s.service == "shield" || one.Region == s.region && slices.ContainsFunc(o.names, one.named)) {
			kept = append(kept, one)
		}
	}
	switch {
	case len(kept) != 0:
	case s.service == "shield":
		created = &setting{Service: "shield", Region: shieldRegion}
	case strings.HasSuffix(target, ".PutParameter"):
		created = &setting{Service: "ssm", Region: s.region, Name: input.Name}
	}
	if o.operator || input.Overwrite {
		o.value = input.Value
	}
	return kept, created, o
}

// follow keeps what a request has changed in the emulator. The operator adds
// settings. A role only changes or removes the ones that are already kept: its
// own parameters come back with the stack or the program that makes them. The
// operator can also delete a setting that the emulator does not take any more,
// and gets the answer that it does not exist. The caller has entered.
func (k *keptSettings) follow(ctx context.Context, changed []setting, o settingOutcome) {
	if o.status != http.StatusOK && o.status != 0 && !(o.operator && o.deletion) {
		return
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), settingCall)
	defer cancel()
	for _, one := range changed {
		k.update(wait, one, o)
	}
}

// update makes the copy of a setting equal to what the emulator has. The caller
// has entered. The setting itself is complete, whatever happens to its copy.
// Without a new copy, the next change still has to find the setting.
func (k *keptSettings) update(ctx context.Context, s setting, o settingOutcome) {
	err := k.readBack(ctx, s, o)
	if err == nil {
		return
	}
	log.Printf("the next start will not have the change to %v: %v", s, publicFailure(err))
	if id := s.id(); o.value != "" {
		if o.status == http.StatusOK {
			delete(k.unread, id)
			delete(k.lacking, id)
		} else if k.lacking[id] == lackRefused {
			delete(k.lacking, id) // The next change asks again. An owed setting stays owed.
		}
		k.unread[id] = append(k.unread[id], o.value)
	}
}

var errMissingSetting = errors.New("the AWS Emulator does not have it")

// readBack removes the copy of a missing setting only if a request deleted it.
// The emulator can lose one in other ways, such as a start of its own. What a
// deletion leaves in the emulator is no news: it can be another parameter. After
// a deletion that succeeded, even what has the name now is another one.
func (k *keptSettings) readBack(ctx context.Context, s setting, o settingOutcome) error {
	present := true
	var err error
	if o.deleted(s) {
		err = errMissingSetting
	} else if s.Service == "shield" {
		var state struct{ SubscriptionState string }
		err = k.emulator.jsonCall(ctx, s.Region, s.Service, cognitoMedia, shieldTarget+"GetSubscriptionState", map[string]any{}, &state)
		if err == nil && state.SubscriptionState != "ACTIVE" {
			err = errMissingSetting
		}
	} else {
		s, present, err = k.emulator.keptParameter(ctx, s)
		if _, known := k.kept[s.id()]; err == nil && present && !known {
			if stack := k.emulator.stackOfParameter(ctx, s); stack != "" {
				log.Printf("the next start will not have the change to %v: the stack %q creates it again", s, stack)
				return nil
			}
		}
	}
	switch {
	// Without an answer, nobody knows whether the role may delete it.
	case err == errMissingSetting && o.deletion && (o.operator || o.status == http.StatusOK):
		present = false
	case err != nil:
		return err
	case o.deletion:
		return nil
	}
	if present {
		if err := k.files.write(s); err != nil {
			return err
		}
		k.kept[s.id()] = s
		delete(k.lacking, s.id())
		delete(k.unread, s.id())
		return nil
	}
	if err := k.files.remove(s); err != nil {
		return err
	}
	delete(k.kept, s.id())
	delete(k.lacking, s.id())
	delete(k.unread, s.id())
	return nil
}

// publicFailure leaves the emulator's message out, which can repeat a value.
func publicFailure(err error) error {
	var refused emulatorFailure
	if errors.As(err, &refused) {
		return fmt.Errorf("the AWS Emulator answered %s with %s", refused.operation, cmp.Or(refused.code, "an error"))
	}
	return err
}

// keptParameter returns the input that creates a parameter as it is now.
func (e *localEmulator) keptParameter(ctx context.Context, s setting) (_ setting, present bool, err error) {
	call := func(operation string, input map[string]any, output any) error {
		return e.jsonCall(ctx, s.Region, "ssm", cognitoMedia, operation, input, output)
	}
	var value struct {
		Parameter struct{ Name, Type, Value string }
	}
	err = call("GetParameter", map[string]any{"Name": s.Name, "WithDecryption": true}, &value)
	var refused emulatorFailure
	if errors.As(err, &refused) && refused.code == "ParameterNotFound" {
		return s, false, errMissingSetting
	}
	if err != nil {
		return s, false, err
	}
	s.Name = value.Parameter.Name // The request can have an ARN.
	var described struct {
		Parameters []struct {
			KeyId, Description, AllowedPattern, Tier, DataType string
			Policies                                           []struct{ PolicyText string }
		}
	}
	filter := []map[string]any{{"Key": "Name", "Option": "Equals", "Values": []string{s.Name}}}
	if err := call("DescribeParameters", map[string]any{"ParameterFilters": filter}, &described); err != nil {
		return s, false, err
	}
	var tags struct{ TagList []map[string]string }
	if err := call("ListTagsForResource", map[string]any{"ResourceType": "Parameter", "ResourceId": s.Name}, &tags); err != nil {
		return s, false, err
	}
	if len(described.Parameters) != 1 || s.Name == "" || value.Parameter.Value == "" {
		return s, false, errors.New("the AWS Emulator does not describe it")
	}
	about := described.Parameters[0]
	if about.KeyId != "" && about.KeyId != defaultSSMKeyName {
		log.Printf("the next start will not have %v: its KMS key ends with the AWS Emulator", s)
		return s, false, nil
	}
	s.Parameter = map[string]any{"Name": s.Name, "Type": value.Parameter.Type, "Value": value.Parameter.Value}
	for member, text := range map[string]string{"Description": about.Description, "AllowedPattern": about.AllowedPattern, "Tier": about.Tier, "DataType": about.DataType} {
		if text != "" {
			s.Parameter[member] = text
		}
	}
	if len(about.Policies) != 0 {
		var policies [][]byte
		for _, policy := range about.Policies {
			policies = append(policies, []byte(policy.PolicyText))
		}
		s.Parameter["Policies"] = "[" + string(bytes.Join(policies, []byte(","))) + "]"
	}
	if len(tags.TagList) != 0 {
		s.Parameter["Tags"] = tags.TagList
	}
	return s, true, nil
}

// stackOfParameter names the stack that has created a parameter. That stack could
// not create it at the next start if it were there already.
func (e *localEmulator) stackOfParameter(ctx context.Context, s setting) string {
	data, status, err := e.query(ctx, s.Region, "cloudformation", url.Values{"Action": {"DescribeStackResources"}, "Version": {"2010-05-15"}, "PhysicalResourceId": {s.Name}})
	var answer struct {
		Resources []struct{ StackName, PhysicalResourceId, ResourceType, ResourceStatus string } `xml:"DescribeStackResourcesResult>StackResources>member"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &answer) != nil {
		return "" // No stack has it.
	}
	for _, resource := range answer.Resources {
		if resource.PhysicalResourceId == s.Name && resource.ResourceType == "AWS::SSM::Parameter" && resource.ResourceStatus != "DELETE_COMPLETE" {
			return resource.StackName
		}
	}
	return ""
}
