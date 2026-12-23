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
	settingWait       = 20 * time.Second // for the settings at the start
	settingCall       = 10 * time.Second
	settingChange     = time.Minute // with every wait, because others wait for it
	settingRetry      = time.Second
	settingRounds     = 5 // for an emulator that answers with a fault of its own
	shieldTarget      = "AWSShield_20160616."
	shieldRegion      = "us-east-1" // Shield is a global service.
	defaultSSMKeyName = "alias/aws/ssm"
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
	return replaceFile(f.root, name, f.sealer.Seal(nil, nil, data, []byte(name)))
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
	restored chan struct{} // closed when the emulator has the settings
	hurry    chan struct{} // asks for the next round now
	workers  sync.WaitGroup

	gate sync.Mutex
	away chan struct{} // closed after a round that did not reach the emulator

	turn chan struct{} // full while a setting is read and written
	kept map[string]setting
	// yields lets the operator's first PutParameter take the place of a parameter
	// that only an earlier start has set, even without Overwrite. returned has
	// these parameters.
	yields   bool
	returned map[string]bool
}

// keepSettings returns the settings of earlier starts to the AWS Emulator and
// keeps the ones that the operator adds.
func (r *ServiceRoutes) keepSettings(support *Support) error {
	kept, err := support.settings.read()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	s := &keptSettings{emulator: r.emulator, files: support.settings, stop: stop, restored: make(chan struct{}), hurry: make(chan struct{}, 1), away: make(chan struct{}), turn: make(chan struct{}, 1), kept: kept, yields: support.yields, returned: map[string]bool{}}
	r.settings = s
	// A policy can have given a service to Tenka since the last start.
	pending := slices.SortedFunc(func(yield func(setting) bool) {
		for _, one := range kept {
			if r.delegated(one.Service) && !yield(one) {
				return
			}
		}
	}, func(a, b setting) int { return cmp.Compare(a.id(), b.id()) })
	s.workers.Go(func() { s.restore(ctx, pending) })
	return nil
}

func (k *keptSettings) close() {
	if k != nil {
		k.stop()
		k.workers.Wait()
	}
}

func (k *keptSettings) restore(ctx context.Context, pending []setting) {
	defer close(k.restored)
	for round := 1; ; round++ {
		reached := true
		pending = slices.DeleteFunc(pending, func(s setting) bool {
			if !reached {
				return false
			}
			err := k.add(ctx, s)
			var refused emulatorFailure
			if errors.As(err, &refused) && (refused.status < http.StatusInternalServerError || round >= settingRounds) {
				log.Printf("the AWS Emulator does not take %v of an earlier start: %v", s, publicFailure(err))
				return true
			}
			reached = err == nil || refused.status != 0
			return err == nil
		})
		if len(pending) == 0 {
			return
		}
		var hurry <-chan struct{}
		if !reached {
			round-- // An emulator that starts later still gets every round.
			hurry = k.hurry
			k.gate.Lock()
			close(k.away)
			k.away = make(chan struct{})
			k.gate.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-hurry:
		case <-time.After(settingRetry):
		}
	}
}

// add creates one setting unless the emulator already has it. What is there is
// newer than the copy: only the simulator has started again. A request can have
// changed or deleted the setting since the start.
func (k *keptSettings) add(ctx context.Context, s setting) error {
	ctx, cancel := context.WithTimeout(ctx, settingCall)
	defer cancel()
	if err := k.enter(ctx); err != nil {
		return err
	}
	defer k.leave()
	s, kept := k.kept[s.id()]
	if !kept {
		return nil
	}
	operation, input := shieldTarget+"CreateSubscription", map[string]any{}
	if s.Service == "ssm" {
		operation, input = "PutParameter", s.Parameter
	}
	err := k.emulator.jsonCall(ctx, s.Region, s.Service, cognitoMedia, operation, input, nil)
	if err == nil && s.Service == "ssm" {
		k.returned[s.id()] = true
	}
	var refused emulatorFailure
	if !errors.As(err, &refused) || refused.code != "ParameterAlreadyExists" && refused.code != "ResourceAlreadyExistsException" {
		return err
	}
	k.update(ctx, s, false)
	return nil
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
// restoration nor another change comes in between.
func (k *keptSettings) change(ctx context.Context, s sdkSignature, target string, body []byte, send func() (*http.Response, error)) (*http.Response, error) {
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayDeadline)
	defer cancel()
	if err := k.enter(wait); err != nil {
		return nil, err
	}
	defer k.leave()
	old, replaces := k.giveWay(wait, s, target, body)
	resp, err := send()
	status := 0
	if err == nil {
		status = resp.StatusCode
	}
	if replaces && status != http.StatusOK && status != 0 {
		_ = k.emulator.jsonCall(wait, old.Region, old.Service, cognitoMedia, "PutParameter", old.Parameter, nil)
	}
	k.follow(ctx, s, target, status, body)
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
	delete(k.returned, id)
	return old, !input.Overwrite && k.emulator.jsonCall(ctx, s.region, "ssm", cognitoMedia, "DeleteParameter", map[string]any{"Name": input.Name}, nil) == nil
}

// follow keeps what a request has changed in the emulator, and only the settings
// that it names: the emulator can lack another one that nobody has deleted. The
// operator adds settings. A role only changes or removes the ones that are
// already kept: its own parameters come back with the stack or the program that
// makes them. The status is 0 if the answer is lost, because the change can have
// happened. The operator can also delete a setting that the emulator does not
// take any more, and gets the answer that it does not exist. The caller has
// entered.
func (k *keptSettings) follow(ctx context.Context, s sdkSignature, target string, status int, body []byte) {
	operator, deleted := s.key == "TCSIMOPERATOR", strings.Contains(target, ".Delete")
	if status != http.StatusOK && status != 0 && !(operator && deleted) {
		return
	}
	var input struct {
		Name, ResourceId, ResourceType string
		Names                          []string
	}
	if s.service == "ssm" && json.Unmarshal(body, &input) != nil {
		return
	}
	names := append(input.Names, input.Name)
	if input.ResourceType == "Parameter" {
		names = append(names, input.ResourceId)
	}
	var changed []setting
	for _, one := range k.kept {
		if one.Service == s.service && (s.service == "shield" || one.Region == s.region && slices.ContainsFunc(names, one.named)) {
			changed = append(changed, one)
		}
	}
	if operator && !deleted && len(changed) == 0 {
		switch {
		case s.service == "shield":
			changed = []setting{{Service: "shield", Region: shieldRegion}}
		case strings.HasSuffix(target, ".PutParameter"):
			changed = []setting{{Service: "ssm", Region: s.region, Name: input.Name}}
		}
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), settingCall)
	defer cancel()
	for _, one := range changed {
		// Without an answer, nobody knows whether the role may delete it.
		k.update(wait, one, deleted && (operator || status == http.StatusOK))
	}
}

// update makes the copy of a setting equal to what the emulator has. The caller
// has entered. The setting itself is complete, whatever happens to its copy.
func (k *keptSettings) update(ctx context.Context, s setting, deleted bool) {
	if err := k.readBack(ctx, s, deleted); err != nil {
		log.Printf("the next start will not have the change to %v: %v", s, publicFailure(err))
	}
}

var errMissingSetting = errors.New("the AWS Emulator does not have it")

// readBack removes the copy of a missing setting only if a request deleted it.
// The emulator can lose one in other ways, such as a start of its own.
func (k *keptSettings) readBack(ctx context.Context, s setting, deleted bool) error {
	present := true
	var err error
	if s.Service == "shield" {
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
	if deleted && err == errMissingSetting {
		present, err = false, nil
	}
	if err != nil {
		return err
	}
	if present {
		if err := k.files.write(s); err != nil {
			return err
		}
		k.kept[s.id()] = s
		return nil
	}
	if err := k.files.remove(s); err != nil {
		return err
	}
	delete(k.kept, s.id())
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
