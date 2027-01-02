package aws

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// standIns send requests for a role whose policies have conditions that the AWS
// Emulator cannot evaluate. A role that exists only for this request signs it.
// It has the policies of the caller's role and the statements that apply,
// without their conditions. So no other session of the caller's role can do more
// than before.
type standIns struct {
	emulator *localEmulator
	roles    *emulatorRoleGrants
	ctx      context.Context
	stop     context.CancelFunc
	prefix   string // of the names of the roles that this simulator makes
	workers  sync.WaitGroup
	mu       sync.Mutex    // held while a worker starts or the simulator stops
	pause    time.Duration // between two looks at a stack
	grace    time.Duration // until a change shows in the state of its stack
}

const (
	standInPath    = "/tenka/stand-in/"
	standInSession = 12 * time.Hour // the longest that IAM allows
	standInPurpose = "TenkaCloud Simulator uses this role until this stack is at rest: "
	standInOnce    = "TenkaCloud Simulator uses this role for one request"

	templateBodyLimit = 51_200 // bytes, as CloudFormation limits TemplateBody

	awaitsChangeSet = "REVIEW_IN_PROGRESS" // a stack that has no resources yet
)

// evaluatedCalls start from a stack whose resources its template names. That is
// not so for RollbackStack and ContinueUpdateRollback.
var evaluatedCalls = []string{"CreateStack", "UpdateStack", "DeleteStack", "ExecuteChangeSet"}

func newStandIns(emulator *localEmulator, roles *emulatorRoleGrants) *standIns {
	ctx, stop := context.WithCancel(context.Background())
	return &standIns{emulator: emulator, roles: roles, ctx: ctx, stop: stop, prefix: "tenka-" + strings.ToLower(rand.Text()) + "-", pause: 2 * time.Second, grace: 30 * time.Second}
}

func (s *standIns) close() {
	s.mu.Lock()
	s.stop() // No worker starts after this. resume finds what is left.
	s.mu.Unlock()
	s.workers.Wait()
}

func (s *standIns) work(task func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() == nil {
		s.workers.Go(task)
	}
}

// standInRole is a role that signs one request.
type standInRole struct {
	signer
	owner         *standIns
	name          string
	region, stack string
	release       func()
}

// stackState is what DescribeStacks and DescribeChangeSet tell about a stack.
type stackState struct {
	ID         string `xml:"StackId"`
	Status     string `xml:"StackStatus"`
	Changed    string `xml:"LastUpdatedTime"`
	Role       string `xml:"RoleARN"`
	Parameters []struct {
		Key   string `xml:"ParameterKey"`
		Value string `xml:"ParameterValue"`
	} `xml:"Parameters>member"`
	Tags []struct{ Key, Value string } `xml:"Tags>member"`
}

// parameters returns the values, and the names of those that CloudFormation
// hides.
func (s stackState) parameters() (values map[string]string, hidden []string) {
	values = map[string]string{}
	for _, one := range s.Parameters {
		if one.Value == "****" {
			hidden = append(hidden, one.Key)
		} else {
			values[one.Key] = one.Value
		}
	}
	return values, hidden
}

func (s stackState) tags() map[string]string {
	values := map[string]string{}
	for _, one := range s.Tags {
		values[one.Key] = one.Value
	}
	return values
}

// forChange returns the role for a request that changes a stack, or nil if the
// caller's own role is right. The role may send only the request that comes
// back: it names what Tenka has read, so nobody can exchange that.
func (s *standIns) forChange(ctx context.Context, region string, caller roleGrant, body []byte) (*standInRole, []byte, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil || !slices.Contains(evaluatedCalls, form.Get("Action")) || form.Get("RoleARN") != "" || !readsOneWay(form) {
		return nil, body, nil
	}
	made, err := s.forForm(ctx, region, caller, form)
	if made == nil {
		return nil, body, err
	}
	return made, []byte(form.Encode()), err
}

var (
	listField = regexp.MustCompile(`^(?:Parameters\.member\.[1-9][0-9]*\.(?:ParameterKey|ParameterValue|UsePreviousValue)|Tags\.member\.[1-9][0-9]*\.(?:Key|Value))$`)
	switches  = []string{"", "true", "false"}

	// plainFields decide what Tenka evaluates.
	plainFields = []string{"Action", "ChangeSetName", "RoleARN", "StackName", "TemplateBody", "TemplateURL", "UsePreviousTemplate"}
)

// readsOneWay reports whether two readers of a request cannot understand it in
// different ways. It knows the forms that are clear, and refuses any other.
func readsOneWay(form url.Values) bool {
	items := map[string]map[string]string{} // such as Tags.member.1
	for field, values := range form {
		if len(values) != 1 || !utf8.ValidString(values[0]) {
			return false
		}
		small := strings.ToLower(field)
		if !strings.HasPrefix(small, "parameters") && !strings.HasPrefix(small, "tags") {
			if slices.ContainsFunc(plainFields, func(name string) bool { return field != name && strings.EqualFold(field, name) }) {
				return false
			}
			continue
		}
		if (field == "Parameters" || field == "Tags") && values[0] == "" {
			continue // an empty list
		}
		if !listField.MatchString(field) {
			return false
		}
		end := strings.LastIndexByte(field, '.')
		if items[field[:end]] == nil {
			items[field[:end]] = map[string]string{}
		}
		items[field[:end]][field[end+1:]] = values[0]
	}
	named, lists := map[string]bool{}, map[string]int{}
	for item, fields := range items {
		list, _, _ := strings.Cut(item, ".")
		lists[list]++
		name, stated := fields["ParameterKey"]
		if list == "Tags" {
			name, stated = "tag "+strings.ToLower(fields["Key"]), fields["Key"] != "" // as condition keys compare it
			if _, valued := fields["Value"]; !valued {
				return false
			}
		} else if _, valued := fields["ParameterValue"]; !slices.Contains(switches, fields["UsePreviousValue"]) || valued == (fields["UsePreviousValue"] == "true") {
			return false
		}
		if !stated || named[name] {
			return false
		}
		named[name] = true
	}
	for list, length := range lists { // A gap could end the list for one of them.
		if form.Has(list) {
			return false
		}
		for i := range length {
			if items[list+".member."+strconv.Itoa(i+1)] == nil {
				return false
			}
		}
	}
	sources := 0
	for _, stated := range []bool{form.Has("TemplateBody"), form.Has("TemplateURL"), form.Get("UsePreviousTemplate") == "true"} {
		if stated {
			sources++
		}
	}
	return sources <= 1 && slices.Contains(switches, form.Get("UsePreviousTemplate"))
}

func (s *standIns) forForm(ctx context.Context, region string, caller roleGrant, form url.Values) (*standInRole, error) {
	if form.Get("StackName") == "" { // The ID of a change set is enough to execute it.
		var change struct {
			State stackState `xml:"DescribeChangeSetResult"`
		}
		if err := s.read(ctx, region, "DescribeChangeSet", "", form.Get("ChangeSetName"), &change); err != nil {
			return nil, unlessMissing(err)
		}
		form.Set("StackName", change.State.ID)
	}
	now, _, err := s.describe(ctx, region, form.Get("StackName"))
	if err != nil {
		return nil, err
	}
	present, next, err := s.subjects(ctx, region, caller.signer, now, form)
	if err != nil || len(present)+len(next) == 0 {
		return nil, err
	}
	policies, err := s.callerPolicies(ctx, region, caller, true)
	if policies == nil {
		return nil, err
	}
	settled, err := settledStatements(policies.statements, stackViews(callerContext(region, policies.principal, policies.role), present, next), form.Get("Action"), region, policies.account(), s.emulator.judge(ctx, region))
	if err != nil || settled == "" {
		return nil, err
	}
	made, err := s.create(ctx, region, form.Get("StackName"), caller, policies, settled)
	if err != nil {
		return nil, err
	}
	// Another request can have changed the stack in the meantime.
	then, _, err := s.describe(ctx, region, form.Get("StackName"))
	if err != nil || then.ID != now.ID || then.Status != now.Status || then.Changed != now.Changed {
		made.leave()
		if err == nil {
			err = fmt.Errorf("the stack %s changed during the evaluation", form.Get("StackName"))
		}
		return nil, err
	}
	return made, nil
}

// callerPolicies decide what a session of a role may do.
type callerPolicies struct {
	principal  rolePrincipal
	role       emulatorRole
	policies   []rolePolicy
	statements []roleStatement // without what a permissions boundary allows, because that is no permission
}

func (c *callerPolicies) account() string { return strings.Split(c.principal.arn, ":")[4] }

// sessionOf returns the ARN of this session as one of the role with a name.
func (c *callerPolicies) sessionOf(role string) string {
	return roleCaller{account: c.account(), role: role, session: c.principal.session}.arn()
}

// callerPolicies returns nil if no other role can stand in for this one.
func (s *standIns) callerPolicies(ctx context.Context, region string, caller roleGrant, forwarded bool) (*callerPolicies, error) {
	session := roleSessionID.FindStringSubmatch(caller.session)
	if session == nil {
		return nil, nil
	}
	e := s.emulator
	arn, err := e.roleWithID(ctx, region, session[1])
	if err != nil {
		return nil, err
	}
	found := &callerPolicies{principal: rolePrincipal{arn: arn, id: session[1], session: session[2], forwarded: forwarded}}
	if found.role, err = e.readRole(ctx, region, found.principal); err != nil {
		return nil, err
	}
	if found.policies, err = e.policies(ctx, region, found.role.name(), found.role.boundaries()); err != nil {
		return nil, err
	}
	for _, policy := range found.policies {
		read, err := roleStatements(policy.document)
		if err != nil {
			return nil, err
		}
		for _, statement := range read {
			if i := slices.IndexFunc(statement.keys, namesCaller); i >= 0 {
				// The emulator would compare the value of the other role.
				log.Printf("a policy of %s has a condition on %s, which another role cannot have. The AWS Emulator evaluates the conditions of this role alone", arn, statement.keys[i])
				return nil, nil
			}
			if !policy.limits || !statement.allow {
				found.statements = append(found.statements, statement)
			}
		}
	}
	return found, nil
}

// namesCaller recognizes a condition key that differs between two roles with
// the same policies and tags, or between a request and the one that Tenka sends
// instead. Only AWS can set a tag that starts with aws:.
func namesCaller(key string) bool {
	return strings.HasPrefix(key, principalTag+"aws:") || slices.Contains([]string{"aws:principalarn", "aws:userid", "aws:sourceidentity", "aws:tokenissuetime",
		"sts:rolesessionname", "cloudformation:changesetname", "cloudformation:templateurl"}, key)
}

// subjects returns the resources that the stack has and those that the request
// gives it. There are none if the emulator can tell what is wrong, if the stack
// has a service role, or if it is not at rest, because a failed update can leave
// resources that no template names. Otherwise the request names the stack by its
// ID, which no other stack gets.
func (s *standIns) subjects(ctx context.Context, region string, caller signer, now stackState, form url.Values) (present, next []provision.Subject, err error) {
	stack, found := form.Get("StackName"), now.ID != ""
	name := stackNameOf(stack)
	if now.Role != "" || found == (form.Get("Action") == "CreateStack") || found && !strings.HasSuffix(now.Status, "_COMPLETE") && now.Status != awaitsChangeSet {
		return nil, nil, nil
	}
	if found {
		stack = now.ID
		form.Set("StackName", stack)
	}
	values, hidden := now.parameters()
	var source []byte
	if found && now.Status != awaitsChangeSet {
		if source, err = s.emulator.presentTemplate(ctx, region, cfnFields("GetTemplate", stack)); err != nil {
			return nil, nil, err
		}
		if present, err = subjectsOf(source, region, name, values, hidden, now.tags()); err != nil {
			return nil, nil, nil
		}
	}
	switch form.Get("Action") {
	case "CreateStack", "UpdateStack":
		if form.Has("TemplateBody") || form.Has("TemplateURL") {
			if source, _, err = s.emulator.namedTemplate(ctx, caller, region, form); err != nil {
				return nil, nil, err
			}
			if len(source) > templateBodyLimit {
				log.Printf("the template of the stack %s is too large to send with the request. The AWS Emulator evaluates the policies of the role for it alone", name)
				return nil, nil, nil
			}
			// The object could change before the emulator reads it.
			form.Del("TemplateURL")
			form.Set("TemplateBody", string(source))
		}
		input := inputOf(form)
		input.kept = slices.DeleteFunc(input.kept, func(name string) bool {
			value, known := values[name]
			if known {
				input.given[name] = value
			}
			return known
		})
		stated, changed := formTags(form)
		if !changed {
			stated = now.tags()
		}
		next, err = subjectsOf(source, region, name, input.given, input.kept, stated)
	case "ExecuteChangeSet":
		var change struct {
			State struct {
				ChangeSet string `xml:"ChangeSetId"`
				stackState
			} `xml:"DescribeChangeSetResult"`
		}
		if err := s.read(ctx, region, "DescribeChangeSet", stack, form.Get("ChangeSetName"), &change); err != nil {
			return nil, nil, unlessMissing(err)
		}
		if change.State.ChangeSet == "" || change.State.ID != now.ID {
			return nil, nil, fmt.Errorf("the change set does not belong to the stack %s", stack)
		}
		form.Set("ChangeSetName", change.State.ChangeSet) // Another one can get its name.
		var template struct {
			Text string `xml:"GetTemplateResult>TemplateBody"`
		}
		if err := s.read(ctx, region, "GetTemplate", stack, form.Get("ChangeSetName"), &template); err != nil {
			return nil, nil, err
		}
		values, hidden = change.State.parameters()
		next, err = subjectsOf([]byte(template.Text), region, name, values, hidden, change.State.tags())
	}
	if err != nil {
		return nil, nil, nil // The emulator owns template errors.
	}
	return present, next, nil
}

func subjectsOf(source []byte, region, stack string, given map[string]string, kept []string, tags map[string]string) ([]provision.Subject, error) {
	template, err := provision.Parse(source, region)
	if err != nil {
		return nil, err
	}
	return template.Subjects(template.Values(given, kept), stack, tags)
}

// stackNameOf returns the name in the ID of a stack, or the name itself.
func stackNameOf(stack string) string {
	if parts := strings.Split(stack, "/"); strings.HasPrefix(stack, "arn:") && len(parts) == 3 {
		return parts[1]
	}
	return stack
}

// formTags returns the tags in a request and whether it states any.
func formTags(form url.Values) (map[string]string, bool) {
	tags, stated := map[string]string{}, false
	for field := range form {
		if member, ok := strings.CutSuffix(field, ".Key"); ok && strings.HasPrefix(member, "Tags.member.") {
			tags[form.Get(field)] = form.Get(member + ".Value")
		}
		stated = stated || strings.HasPrefix(field, "Tags")
	}
	return tags, stated
}

// describe reads a stack. A stack that does not exist is no error.
func (s *standIns) describe(ctx context.Context, region, stack string) (state stackState, found bool, err error) {
	question := cfnFields("DescribeStacks", stack)
	data, status, err := s.emulator.query(ctx, region, "cloudformation", question)
	if err != nil {
		return state, false, err
	}
	if unknownToStacks(question, status, data) {
		return state, false, nil
	}
	var answer struct {
		Stacks []stackState `xml:"DescribeStacksResult>Stacks>member"`
	}
	if status != http.StatusOK || xml.Unmarshal(data, &answer) != nil || len(answer.Stacks) != 1 || answer.Stacks[0].Status == "" || answer.Stacks[0].ID == "" {
		return state, false, fmt.Errorf("cannot read the stack %s (HTTP %d)", stack, status)
	}
	return answer.Stacks[0], true, nil
}

// unlessMissing drops the error about something that does not exist. The
// emulator tells it to the caller.
func unlessMissing(err error) error {
	if errors.Is(err, errMissing) {
		return nil
	}
	return err
}

// read asks about one change set.
func (s *standIns) read(ctx context.Context, region, action, stack, changeSet string, answer any) error {
	form := cfnFields(action, stack)
	if form.Set("ChangeSetName", changeSet); stack == "" {
		form.Del("StackName")
	}
	data, status, err := s.emulator.query(ctx, region, "cloudformation", form)
	if err == nil && unknownToStacks(form, status, data) {
		return errMissing
	}
	if err == nil && (status != http.StatusOK || xml.Unmarshal(data, answer) != nil) {
		err = fmt.Errorf("cannot read the change set of the stack %s (HTTP %d)", stack, status)
	}
	return err
}

// create makes the role and starts its session.
func (s *standIns) create(ctx context.Context, region, stack string, session roleGrant, caller *callerPolicies, settled string) (made *standInRole, err error) {
	e, role := s.emulator, caller.role
	purpose := standInOnce
	if stack != "" {
		purpose = standInPurpose + region + " " + stack
	}
	operator, err := e.operator(ctx, region)
	if err != nil {
		return nil, err
	}
	trust, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": map[string]any{
		"Effect": "Allow", "Action": "sts:AssumeRole", "Principal": map[string]string{"AWS": operator}}})
	if err != nil {
		return nil, err
	}
	made = &standInRole{owner: s, name: s.prefix + strings.ToLower(rand.Text()), region: region, stack: stack}
	defer func() {
		if err != nil {
			made.leave()
			made = nil
		}
	}()
	form := iamForm("CreateRole", "RoleName", made.name, "Path", standInPath, "AssumeRolePolicyDocument", string(trust),
		"MaxSessionDuration", strconv.Itoa(int(standInSession/time.Second)), "Description", purpose)
	if boundary := strings.Join(role.boundaries(), " "); boundary != "" {
		form.Set("PermissionsBoundary", boundary) // IAM refuses more than one.
	}
	i := 0
	for _, tag := range role.Tags.Members {
		if strings.HasPrefix(tag.Key, "aws:") {
			continue // Only AWS can set it.
		}
		i++
		form.Set("Tags.member."+strconv.Itoa(i)+".Key", tag.Key)
		form.Set("Tags.member."+strconv.Itoa(i)+".Value", *tag.Value)
	}
	steps := []url.Values{form}
	for _, policy := range caller.policies {
		switch {
		case policy.limits:
		case policy.inline:
			steps = append(steps, iamForm("PutRolePolicy", "RoleName", made.name, "PolicyName", policy.name, "PolicyDocument", policy.document))
		default:
			steps = append(steps, iamForm("AttachRolePolicy", "RoleName", made.name, "PolicyArn", policy.name))
		}
	}
	steps = append(steps, iamForm("PutRolePolicy", "RoleName", made.name, "PolicyName", made.name, "PolicyDocument", settled))
	for _, step := range steps {
		if err := s.change(ctx, region, step); err != nil {
			return made, err
		}
	}
	data, status, err := e.query(ctx, region, "sts", url.Values{"Action": {"AssumeRole"}, "Version": {routeVersions["sts"]},
		"RoleArn": {"arn:aws:iam::" + caller.account() + ":role" + standInPath + made.name}, "RoleSessionName": {caller.principal.session},
		"DurationSeconds": {strconv.Itoa(int(standInSession / time.Second))}})
	var answer struct {
		Key     string    `xml:"AssumeRoleResult>Credentials>AccessKeyId"`
		Secret  string    `xml:"AssumeRoleResult>Credentials>SecretAccessKey"`
		Token   string    `xml:"AssumeRoleResult>Credentials>SessionToken"`
		Expires time.Time `xml:"AssumeRoleResult>Credentials>Expiration"`
	}
	if err != nil {
		return made, err
	}
	if status != http.StatusOK || xml.Unmarshal(data, &answer) != nil || answer.Key == "" || answer.Secret == "" || answer.Token == "" {
		return made, fmt.Errorf("cannot assume the role %s (HTTP %d)", made.name, status)
	}
	made.signer = signer{answer.Key, answer.Secret, answer.Token}
	// What Tenka does for the stack is still a matter of the caller's role.
	made.release = s.roles.lend(made.signer, session.session, answer.Expires)
	return made, nil
}

// change sends a request to IAM. Something that does not exist is already gone.
func (s *standIns) change(ctx context.Context, region string, form url.Values) error {
	data, status, err := s.emulator.query(ctx, region, "iam", form)
	if err != nil {
		return err
	}
	var failure struct {
		Code string `xml:"Error>Code"`
	}
	_ = xml.Unmarshal(data, &failure)
	if status != http.StatusOK && (failure.Code != "NoSuchEntity" || form.Get("Action") == "PutRolePolicy" || form.Get("Action") == "AttachRolePolicy") {
		return fmt.Errorf("the AWS Emulator refused %s (HTTP %d, %s)", form.Get("Action"), status, failure.Code)
	}
	return nil
}

// sent decides how long the role stays. A request without an answer can have
// started the change.
func (m *standInRole) sent(refused bool) {
	if refused {
		m.leave()
		return
	}
	m.owner.work(func() {
		if m.owner.rest(m.region, m.stack) {
			m.leave()
		}
	})
}

// leave removes the role in the background.
func (m *standInRole) leave() {
	if m.release != nil {
		m.release()
	}
	m.owner.work(func() { m.owner.remove(m.region, m.name) })
}

// rest waits until nothing changes the stack. It returns false if the simulator
// stops first.
func (s *standIns) rest(region, stack string) bool {
	seen, start := false, time.Now()
	for {
		state, found, err := s.describe(s.ctx, region, stack)
		moving := found && strings.HasSuffix(state.Status, "_IN_PROGRESS") && state.Status != awaitsChangeSet
		seen = seen || moving
		if err == nil && !moving && (seen || time.Since(start) >= s.grace) {
			return true
		}
		if !s.wait(s.pause) {
			return false
		}
	}
}

func (s *standIns) wait(pause time.Duration) bool {
	select {
	case <-s.ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

// remove deletes a role and tries again until it is gone.
func (s *standIns) remove(region, name string) {
	for {
		err := s.delete(region, name)
		if err == nil {
			return
		}
		log.Printf("cannot remove the role %s from the AWS Emulator yet: %v", name, err)
		if !s.wait(s.grace) {
			return
		}
	}
}

func (s *standIns) delete(region, name string) error {
	policies, err := s.emulator.policies(s.ctx, region, name, nil)
	if err != nil {
		var role emulatorRole
		if s.emulator.iam(s.ctx, region, iamForm("GetRole", "RoleName", name), &role) != nil && s.change(s.ctx, region, iamForm("DeleteRole", "RoleName", name)) == nil {
			return nil // It was already gone.
		}
		return err
	}
	for _, policy := range policies {
		form := iamForm("DetachRolePolicy", "RoleName", name, "PolicyArn", policy.name)
		if policy.inline {
			form = iamForm("DeleteRolePolicy", "RoleName", name, "PolicyName", policy.name)
		}
		if err := s.change(s.ctx, region, form); err != nil {
			return err
		}
	}
	return s.change(s.ctx, region, iamForm("DeleteRole", "RoleName", name))
}

var standInTask = regexp.MustCompile(`^` + regexp.QuoteMeta(standInPurpose) + `([a-z0-9-]{1,32}) (\S+)$`)

// resume takes care of the roles that an earlier simulator left behind. The
// AWS Emulator can start after this one, so roles for new requests can exist by
// then.
func (s *standIns) resume() {
	for {
		left, err := s.leftovers()
		if err == nil {
			for _, role := range left {
				role.sent(role.stack == "") // Nothing waits for the answer to one request.
			}
			return
		}
		if !s.wait(s.pause) {
			return
		}
	}
}

func (s *standIns) leftovers() ([]*standInRole, error) {
	var left []*standInRole
	for marker := ""; ; {
		form := iamForm("ListRoles", "PathPrefix", standInPath)
		if marker != "" {
			form.Set("Marker", marker)
		}
		var page struct {
			Roles []struct {
				Name        string `xml:"RoleName"`
				Description string `xml:"Description"`
			} `xml:"ListRolesResult>Roles>member"`
			Marker string `xml:"ListRolesResult>Marker"`
		}
		if err := s.emulator.iam(s.ctx, browserRegion, form, &page); err != nil {
			return nil, err
		}
		for _, role := range page.Roles {
			if strings.HasPrefix(role.Name, s.prefix) {
				continue // Its request takes care of it.
			}
			if role.Description == standInOnce {
				left = append(left, &standInRole{owner: s, name: role.Name, region: browserRegion})
			} else if task := standInTask.FindStringSubmatch(role.Description); task != nil {
				left = append(left, &standInRole{owner: s, name: role.Name, region: task[1], stack: task[2]})
			}
		}
		if page.Marker == "" {
			return left, nil
		}
		if page.Marker == marker {
			return nil, errors.New("the AWS Emulator repeats a page of roles")
		}
		marker = page.Marker
	}
}
