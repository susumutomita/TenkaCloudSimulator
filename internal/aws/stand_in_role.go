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

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// standIns run a change of a stack for a role whose policies have conditions
// that the AWS Emulator cannot evaluate. A role that exists only for this
// change signs the request. It has the policies of the caller's role and the
// statements that apply to the change without their conditions. So no other
// session of the caller's role can do more than before.
type standIns struct {
	emulator *localEmulator
	roles    *emulatorRoleGrants
	ctx      context.Context
	stop     context.CancelFunc
	workers  sync.WaitGroup
	mu       sync.Mutex    // held while a worker starts or the simulator stops
	pause    time.Duration // between two looks at a stack
	grace    time.Duration // until a change shows in the state of its stack
}

const (
	standInPath    = "/tenka/stand-in/"
	standInSession = 12 * time.Hour // the longest that IAM allows
	standInPurpose = "TenkaCloud Simulator uses this role until this stack is at rest: "

	templateBodyLimit = 51_200 // bytes, as CloudFormation limits TemplateBody

	awaitsChangeSet = "REVIEW_IN_PROGRESS" // a stack that has no resources yet
)

func newStandIns(emulator *localEmulator, roles *emulatorRoleGrants) *standIns {
	ctx, stop := context.WithCancel(context.Background())
	return &standIns{emulator: emulator, roles: roles, ctx: ctx, stop: stop, pause: 2 * time.Second, grace: 30 * time.Second}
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
	if err != nil || !slices.Contains(stackCalls, form.Get("Action")) || form.Get("RoleARN") != "" {
		return nil, body, nil
	}
	for _, values := range form {
		if len(values) != 1 {
			return nil, body, nil // Two readers could choose different values.
		}
	}
	made, err := s.forForm(ctx, region, caller, form)
	if made == nil {
		return nil, body, err
	}
	return made, []byte(form.Encode()), err
}

func (s *standIns) forForm(ctx context.Context, region string, caller roleGrant, form url.Values) (*standInRole, error) {
	if form.Get("StackName") == "" { // The ID of a change set is enough to execute it.
		var change struct {
			State stackState `xml:"DescribeChangeSetResult"`
		}
		if err := s.read(ctx, region, "DescribeChangeSet", "", form.Get("ChangeSetName"), &change); err != nil {
			return nil, err
		}
		form.Set("StackName", change.State.ID)
	}
	session := roleSessionID.FindStringSubmatch(caller.session)
	if session == nil {
		return nil, nil
	}
	present, next, err := s.subjects(ctx, region, caller.signer, form)
	if err != nil || len(present)+len(next) == 0 {
		return nil, err
	}
	e := s.emulator
	arn, err := e.roleWithID(ctx, region, session[1])
	if err != nil {
		return nil, err
	}
	principal := rolePrincipal{arn: arn, id: session[1], session: session[2], forwarded: true}
	role, err := e.role(ctx, region, principal)
	if err != nil {
		return nil, err
	}
	policies, err := e.policies(ctx, region, role.name(), role.Boundary)
	if err != nil {
		return nil, err
	}
	var statements []roleStatement
	for _, policy := range policies {
		read, err := roleStatements(policy.document)
		if err != nil {
			return nil, err
		}
		for _, statement := range read {
			if slices.ContainsFunc(statement.keys, namesCaller) {
				// The emulator would compare the name of the other role.
				log.Printf("a policy of %s has a condition on the caller itself. The AWS Emulator evaluates the policies of this role for stacks alone", arn)
				return nil, nil
			}
		}
		for _, statement := range read {
			// A permissions boundary allows nothing itself.
			if !policy.limits || !statement.allow {
				statements = append(statements, statement)
			}
		}
	}
	settled, err := settledStatements(statements, stackViews(callerContext(region, principal, role), present, next), region, strings.Split(arn, ":")[4], e.judge(ctx, region))
	if err != nil || settled == "" {
		return nil, err
	}
	return s.create(ctx, region, form.Get("StackName"), caller, role, policies, session[2], settled)
}

// namesCaller recognizes a condition key that differs between two roles with
// the same policies and tags.
func namesCaller(key string) bool {
	return slices.Contains([]string{"aws:principalarn", "aws:userid", "aws:sourceidentity", "sts:rolesessionname"}, key)
}

// subjects returns the resources that the stack has and those that the request
// gives it. There are none if the emulator can tell what is wrong, or if the
// stack has a service role.
func (s *standIns) subjects(ctx context.Context, region string, caller signer, form url.Values) (present, next []provision.Subject, err error) {
	stack := form.Get("StackName")
	name := stackNameOf(stack)
	now, found, err := s.describe(ctx, region, stack)
	if err != nil || now.Role != "" {
		return nil, nil, err
	}
	values, hidden := now.parameters()
	var source []byte
	if found && now.Status != awaitsChangeSet {
		if source, err = s.emulator.presentTemplate(ctx, region, stack); err != nil {
			return nil, nil, err
		}
		if present, err = subjectsOf(source, region, name, values, hidden, now.tags()); err != nil {
			return nil, nil, nil
		}
	}
	switch form.Get("Action") {
	case "CreateStack", "UpdateStack":
		if form.Has("TemplateBody") && form.Has("TemplateURL") {
			return nil, nil, nil
		}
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
			return nil, nil, err
		}
		if change.State.ChangeSet == "" {
			return nil, nil, fmt.Errorf("a change set of the stack %s has no ID", stack)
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
	data, status, err := s.emulator.query(ctx, region, "cloudformation", cfnFields("DescribeStacks", stack))
	if err != nil {
		return state, false, err
	}
	if status == http.StatusBadRequest && queryErrorCode(data) == "ValidationError" {
		return state, false, nil
	}
	var answer struct {
		Stacks []stackState `xml:"DescribeStacksResult>Stacks>member"`
	}
	if status != http.StatusOK || xml.Unmarshal(data, &answer) != nil || len(answer.Stacks) != 1 || answer.Stacks[0].Status == "" {
		return state, false, fmt.Errorf("cannot read the stack %s (HTTP %d)", stack, status)
	}
	return answer.Stacks[0], true, nil
}

// read asks about one change set.
func (s *standIns) read(ctx context.Context, region, action, stack, changeSet string, answer any) error {
	form := cfnFields(action, stack)
	if form.Set("ChangeSetName", changeSet); stack == "" {
		form.Del("StackName")
	}
	data, status, err := s.emulator.query(ctx, region, "cloudformation", form)
	if err == nil && (status != http.StatusOK || xml.Unmarshal(data, answer) != nil) {
		err = fmt.Errorf("cannot read the change set of the stack %s (HTTP %d)", stack, status)
	}
	return err
}

// create makes the role and starts its session.
func (s *standIns) create(ctx context.Context, region, stack string, caller roleGrant, role emulatorRole, policies []rolePolicy, session, settled string) (made *standInRole, err error) {
	e := s.emulator
	operator, err := e.operator(ctx, region)
	if err != nil {
		return nil, err
	}
	trust, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": map[string]any{
		"Effect": "Allow", "Action": "sts:AssumeRole", "Principal": map[string]string{"AWS": operator}}})
	if err != nil {
		return nil, err
	}
	made = &standInRole{owner: s, name: "tenka-" + strings.ToLower(rand.Text()), region: region, stack: stack}
	defer func() {
		if err != nil {
			made.leave()
			made = nil
		}
	}()
	form := iamForm("CreateRole", "RoleName", made.name, "Path", standInPath, "AssumeRolePolicyDocument", string(trust),
		"MaxSessionDuration", strconv.Itoa(int(standInSession/time.Second)), "Description", standInPurpose+region+" "+stack)
	if role.Boundary != "" {
		form.Set("PermissionsBoundary", role.Boundary)
	}
	i := 0
	for _, tag := range role.Tags {
		if strings.HasPrefix(tag.Key, "aws:") {
			continue // Only AWS can set it.
		}
		i++
		form.Set("Tags.member."+strconv.Itoa(i)+".Key", tag.Key)
		form.Set("Tags.member."+strconv.Itoa(i)+".Value", tag.Value)
	}
	steps := []url.Values{form}
	for _, policy := range policies {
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
	account := strings.Split(role.ARN, ":")[4]
	data, status, err := e.query(ctx, region, "sts", url.Values{"Action": {"AssumeRole"}, "Version": {routeVersions["sts"]},
		"RoleArn": {"arn:aws:iam::" + account + ":role" + standInPath + made.name}, "RoleSessionName": {session},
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
		return made, fmt.Errorf("cannot assume the role for a change of the stack %s (HTTP %d)", stack, status)
	}
	made.signer = signer{answer.Key, answer.Secret, answer.Token}
	// What Tenka does for the stack is still a matter of the caller's role.
	made.release = s.roles.lend(made.signer, caller.session, answer.Expires)
	return made, nil
}

// change sends a request to IAM. Something that does not exist is already gone.
func (s *standIns) change(ctx context.Context, region string, form url.Values) error {
	data, status, err := s.emulator.query(ctx, region, "iam", form)
	if err != nil {
		return err
	}
	if status != http.StatusOK && (queryErrorCode(data) != "NoSuchEntity" || form.Get("Action") == "PutRolePolicy" || form.Get("Action") == "AttachRolePolicy") {
		return fmt.Errorf("the AWS Emulator refused %s (HTTP %d, %s)", form.Get("Action"), status, queryErrorCode(data))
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
	policies, err := s.emulator.policies(s.ctx, region, name, "")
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
// AWS Emulator can start after this one.
func (s *standIns) resume() {
	for {
		left, err := s.leftovers()
		if err == nil {
			for _, role := range left {
				role.sent(false)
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
			if task := standInTask.FindStringSubmatch(role.Description); task != nil {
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
