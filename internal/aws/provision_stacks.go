package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/publiclayer"
)

const (
	inlineTemplateLimit = 51200    // CloudFormation's TemplateBody limit
	layerArchiveLimit   = 50 << 20 // Lambda's direct upload limit
	provisionDeadline   = 2 * time.Minute
	localPolicyPath     = "/tenka/aws-managed/"
)

var layerVersionARN = regexp.MustCompile(`^arn:aws:lambda:[a-z0-9-]{1,32}:[0-9]{12}:layer:([A-Za-z0-9_-]{1,140}):[1-9][0-9]{0,9}$`)

// stackProvisioner supplies what the AWS Emulator lacks for the resource
// types that the operator assigned to Tenka. The emulator keeps ownership of
// the stack: order, rollback, update and deletion.
type stackProvisioner struct {
	disableFolding bool

	types    []string
	emulator *localEmulator
	layers   map[string]string  // layer version ARN to archive path
	public   *publiclayer.Store // for the other layer versions, or nil
	channel  *provisionChannel
	builds   *buildBridge            // nil until ServeOwned connects Tenka's CodeBuild
	hosts    map[string]functionHost // that functions may reach
	egress   *functionEgress         // nil until ServeOwned, or if functions may reach nothing
	images   *FunctionContainers     // nil if nobody runs container images
	zones    *hostedZones            // nil if the operator states none

	supplying gate
	local     map[string]string // region and ARN of a managed policy to the ARN of its copy
}

// signer is the identity that a rewritten request keeps.
type signer struct{ key, secret, token string }

// namedDistribution is the type whose names need the listener for browsers.
const namedDistribution = "AWS::CloudFront::Distribution"

// stackProject is the type of a build project.
const stackProject = "AWS::CodeBuild::Project"

// ConfigureProvisioning turns on template preparation for the types a policy
// gives to Tenka. Layer archives are ARN=path assignments.
func (routes *ServiceRoutes) ConfigureProvisioning(types, layers []string) error {
	if routes != nil && routes.emulator != nil && routes.external["cloudformation"] {
		routes.channel = newProvisionChannel(routes.emulator)
		routes.channel.roles = routes.roles
		if routes.stacks != nil {
			routes.stacks.expect = routes.channel.expect
		}
		if routes.roles != nil {
			// Even without a type for Tenka, an update of a role can need a look
			// at its template and at the present one.
			routes.roles.keep = true
		}
		if routes.conditions {
			routes.standIns = newStandIns(routes.emulator, routes.roles)
		}
	}
	if !routes.enabled("codepipeline") || routes.delegated("codepipeline") {
		// The AWS Emulator creates the pipelines of its own CodePipeline. Notification
		// rules are for the pipelines of Tenka only.
		types = slices.DeleteFunc(slices.Clone(types), func(kind string) bool {
			return kind == "AWS::CodePipeline::Pipeline" || kind == "AWS::CodeStarNotifications::NotificationRule"
		})
	}
	if len(types) == 0 {
		if len(layers) != 0 {
			return errors.New("--aws-lambda-layer requires a policy that lets tenka provision AWS::Lambda::Function")
		}
		return nil
	}
	if routes == nil || routes.emulator == nil || !routes.external["cloudformation"] {
		return errors.New("stack provisioning requires CloudFormation in the AWS Emulator")
	}
	if slices.Contains(types, namedDistribution) && !routes.browser {
		return errors.New("the names of " + namedDistribution + " require the feature browser.endpoints")
	}
	archives := make(map[string]string, len(layers))
	for _, layer := range layers {
		arn, path, ok := strings.Cut(layer, "=")
		if !ok || !layerVersionARN.MatchString(arn) || archives[arn] != "" {
			return errors.New("expected distinct --aws-lambda-layer <layer version ARN>=<zip file> assignments")
		}
		if _, err := readLayerArchive(path); err != nil {
			return err
		}
		archives[arn] = path
	}
	if len(archives) != 0 && !slices.Contains(types, "AWS::Lambda::Function") {
		return errors.New("--aws-lambda-layer requires a policy that lets tenka provision AWS::Lambda::Function")
	}
	routes.provisioner = &stackProvisioner{types: types, emulator: routes.emulator, layers: archives, public: routes.publicLayers, channel: routes.channel, local: map[string]string{}}
	routes.channel.naming = routes.naming()
	if routes.stacks != nil {
		routes.stacks.render = func(ctx context.Context, region, stack string, source []byte, input stackInput) ([]byte, error) {
			input.update = false // This owner accepts new stacks only.
			return routes.provisioner.render(ctx, region, stack, source, input)
		}
		// One owner per type: the composite stack extension leaves pools alone.
		routes.stacks.poolMFA = routes.stacks.poolMFA && !slices.Contains(types, "AWS::Cognito::UserPool")
	}
	return nil
}

func (s *stackProvisioner) provisions(kind string) bool {
	return s != nil && slices.Contains(s.types, kind)
}

// ServeOwned connects the services that Tenka owns to the principals of the
// AWS Emulator: roles, state machines and Lambda functions. handler is the
// simulator's own endpoint, and secret signs for its operator. Call it before
// the first request.
func (routes *ServiceRoutes) ServeOwned(handler http.Handler, secret string) {
	if routes == nil || routes.emulator == nil {
		return
	}
	// Roles of an earlier start can be left even if the conditions are now a
	// matter of the AWS Emulator again.
	left := routes.standIns
	if left == nil && routes.external["cloudformation"] {
		left = newStandIns(routes.emulator, routes.roles)
		routes.oldStandIns = left
	}
	if left != nil {
		left.work(left.resume)
	}
	local := localServer{handler, secret}
	owners := map[string]functionServer{}
	for service := range ownedResources {
		if routes.enabled(service) && !routes.delegated(service) {
			owners[service] = local
		}
	}
	routes.calls = newRoleCalls(routes.emulator, owners)
	if routes.channel != nil {
		routes.channel.owned = owners["codepipeline"]
	}
	if routes.roles != nil && len(owners) != 0 {
		routes.roles.keep = true
	}
	if routes.calls.serves("codebuild") && routes.provisioner != nil {
		builds := newBuildBridge(routes.emulator, local)
		routes.provisioner.builds = builds
		if routes.provisioner.provisions("AWS::StepFunctions::StateMachine") {
			builds.workers.Go(builds.resume)
		}
	}
	routes.serveFunctions()
}

func readLayerArchive(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|openWithoutWaiting, 0)
	if err != nil {
		return nil, fmt.Errorf("layer archive: %w", err)
	}
	defer file.Close()
	// Ask the open file. The path can name another one at any time.
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("layer archive %s must be a regular file", path)
	}
	return layerArchive(path, file)
}

// layerArchive applies the limit to the bytes that it reads. The file can grow
// at any time.
func layerArchive(path string, file io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(file, layerArchiveLimit+1))
	if err != nil {
		return nil, fmt.Errorf("layer archive: %w", err)
	}
	if len(data) > layerArchiveLimit {
		return nil, fmt.Errorf("layer archive %s exceeds 50 MiB", path)
	}
	if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil {
		return nil, fmt.Errorf("layer archive %s is not a zip file", path)
	}
	return data, nil
}

// stackForm reads a CloudFormation request. Every path of a request calls it
// before anything else, so that no step takes another value of an ambiguous
// request than the owner of the stack does.
func stackForm(body []byte) (url.Values, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, ssmFailure{"ValidationError", "Invalid CloudFormation query."}
	}
	for name, values := range form {
		if len(values) != 1 {
			return nil, ssmFailure{"ValidationError", "Ambiguous CloudFormation query: " + name + " is repeated."}
		}
	}
	if !takesTemplate(form) {
		return form, nil
	}
	if reused := reusesTemplate(form); form.Get("StackName") == "" || form.Has("TemplateBody") && form.Has("TemplateURL") || reused && (form.Has("TemplateBody") || form.Has("TemplateURL")) {
		return nil, ssmFailure{"ValidationError", "Specify one StackName and only one of TemplateBody, TemplateURL and UsePreviousTemplate."}
	}
	return form, nil
}

func reusesTemplate(form url.Values) bool {
	previous := form.Get("UsePreviousTemplate")
	return previous != "" && !strings.EqualFold(previous, "false")
}

func takesTemplate(form url.Values) bool {
	return slices.Contains([]string{"CreateStack", "UpdateStack", "CreateChangeSet"}, form.Get("Action"))
}

// prepare returns the body to send for the request in form, and the template
// that it brings. The body is the caller's own unless a template needs something
// the emulator cannot supply.
func (s *stackProvisioner) prepare(ctx context.Context, caller signer, region string, form url.Values, body []byte) (request, template []byte, err error) {
	if !takesTemplate(form) {
		return body, nil, nil
	}
	stack, location := form.Get("StackName"), form.Get("TemplateURL")
	source, object, err := s.emulator.namedTemplate(ctx, caller, region, form)
	if err != nil {
		return nil, nil, err
	}
	if body, err = s.zones.localizeParameters(ctx, form, body); err != nil {
		return nil, nil, ssmFailure{"ValidationError", err.Error()}
	}
	input, reused := inputOf(form), reusesTemplate(form)
	var present []byte
	if reused && input.update && len(input.given) != 0 {
		if source, present, err = s.previousTemplate(ctx, region, stack); err != nil {
			return nil, nil, ssmFailure{"ValidationError", err.Error()}
		}
	}
	if len(source) == 0 || !reused && location == "" && len(source) > inlineTemplateLimit {
		return body, nil, nil // UsePreviousTemplate, or a template that the emulator refuses
	}
	rendered, err := s.render(ctx, region, stack, source, input)
	if err != nil {
		return nil, nil, ssmFailure{"ValidationError", err.Error()}
	}
	switch {
	case rendered == nil && !reused:
		return body, source, nil
	case reused && bytes.Equal(rendered, present):
		return body, nil, nil // The parameters change nothing that Tenka prepared.
	case rendered == nil:
		rendered = source
	}
	form.Del("UsePreviousTemplate")
	if location == "" {
		if len(rendered) > inlineTemplateLimit {
			return nil, nil, ssmFailure{"ValidationError", "The prepared template exceeds 51200 bytes. Pass the template with TemplateURL."}
		}
		form.Set("TemplateBody", string(rendered))
		return []byte(form.Encode()), rendered, nil
	}
	digest := sha256.Sum256(rendered)
	object.key += ".tenka-" + hex.EncodeToString(digest[:6]) + ".json"
	object.version = ""
	if err := s.emulator.writeObject(ctx, region, object, rendered); err != nil {
		return nil, nil, err
	}
	form.Set("TemplateURL", object.url())
	return []byte(form.Encode()), rendered, nil
}

// previousTemplate returns the caller's own template of a stack and the prepared
// one that the stack has, if that has the stand-in of a container image, typed values
// of a build project or the helper of a table. All hold the values that the parameters
// had, so other ones need another template. It returns nothing for every other stack.
func (s *stackProvisioner) previousTemplate(ctx context.Context, region, stack string) (source, present []byte, err error) {
	images, projects, tables := s.images != nil && s.egress != nil, s.provisions(stackProject), s.provisions(stackTable)
	if !images && !projects && !tables {
		return nil, nil, nil
	}
	question := cfnFields("GetTemplate", stack)
	question.Set("TemplateStage", "Original") // A transform would break the seal.
	if present, err = s.emulator.presentTemplate(ctx, region, question); err != nil {
		return nil, nil, err
	}
	template, err := provision.Parse(present, region)
	if err != nil {
		return nil, nil, nil
	}
	source, sealed := provision.Original(present, s.emulator.secret)
	if (!images || !template.HasStandIns()) && (!tables || !template.Has(provision.TableIndexesType)) {
		if !projects || !sealed || !template.Has(stackProject) {
			return nil, nil, nil
		}
		if original, err := provision.Parse(source, region); err != nil || !original.UntypedProjects(s.types) {
			return nil, nil, nil
		}
		return source, present, nil
	}
	if !sealed {
		return nil, nil, errors.New("the parameters can change a function with a container image or the indexes of a table, and tenka cannot read the original template of the stack. Send the template again instead of UsePreviousTemplate")
	}
	return source, present, nil
}

// stackInput is what a request says about its stack besides the template.
type stackInput struct {
	given  map[string]string // the parameters whose value the request states
	kept   []string          // the parameters that keep their value
	update bool              // the stack can exist
}

func inputOf(form url.Values) stackInput {
	input := stackInput{given: map[string]string{}, update: updatesStack(form)}
	for field := range form {
		member, ok := strings.CutSuffix(field, ".ParameterKey")
		if !ok || !strings.HasPrefix(member, "Parameters.member.") {
			continue
		}
		if name := form.Get(field); form.Get(member+".UsePreviousValue") == "true" {
			input.kept = append(input.kept, name)
		} else {
			input.given[name] = form.Get(member + ".ParameterValue")
		}
	}
	return input
}

// updatesStack reports a request with a template for a stack that can exist.
func updatesStack(form url.Values) bool {
	action := form.Get("Action")
	return action == "UpdateStack" || action == "CreateChangeSet" && form.Get("ChangeSetType") != "CREATE"
}

// namedTemplate returns the template of a request, and its object if it is in S3.
func (e *localEmulator) namedTemplate(ctx context.Context, caller signer, region string, form url.Values) ([]byte, templateObject, error) {
	location := form.Get("TemplateURL")
	if location == "" {
		return []byte(form.Get("TemplateBody")), templateObject{}, nil
	}
	object, err := parseTemplateURL(location)
	if err != nil {
		return nil, object, err
	}
	source, err := e.readObject(ctx, caller, region, object)
	return source, object, err
}

// presentTemplate returns the template that a GetTemplate question names, or nil
// if there is no such stack or change set. Only a whole template is an answer:
// from a part of one, nobody could tell what Tenka did for the stack.
func (e *localEmulator) presentTemplate(ctx context.Context, region string, question url.Values) ([]byte, error) {
	data, status, err := e.query(ctx, region, "cloudformation", question)
	if err != nil {
		return nil, err
	}
	if unknownToStacks(question, status, data) {
		return nil, nil
	}
	var answer struct {
		Text string `xml:"GetTemplateResult>TemplateBody"`
	}
	whole := status == http.StatusOK && xml.Unmarshal(data, &answer) == nil
	if whole {
		// Tenka wrote no template that is only unusual. It writes JSON, so a text
		// that ends inside of JSON can be a part of one of its templates.
		_, err := provision.Parse([]byte(answer.Text), region)
		end := json.NewDecoder(strings.NewReader(answer.Text)).Decode(new(json.RawMessage))
		unusual := errors.Is(err, provision.ErrDuplicate) || errors.Is(err, provision.ErrUnsupported)
		whole = err == nil || unusual && end != io.EOF && end != io.ErrUnexpectedEOF
	}
	if !whole {
		return nil, fmt.Errorf("cannot read the present template of the stack %s (HTTP %d)", question.Get("StackName"), status)
	}
	return []byte(answer.Text), nil
}

// unknownToStacks reports the answer that CloudFormation does not know the stack
// of a question, or the resource or the change set that the question names. It is
// complete and repeats the name. Every other text can be about something that
// exists, such as "Template does not exist for stack [s] in CREATE_FAILED state".
func unknownToStacks(question url.Values, status int, data []byte) bool {
	var failure struct {
		Code    string `xml:"Error>Code"`
		Message string `xml:"Error>Message"`
	}
	if status/100 != 4 || xml.Unmarshal(data, &failure) != nil {
		return false
	}
	stack, resource, change := question.Get("StackName"), question.Get("LogicalResourceId"), question.Get("ChangeSetName")
	switch failure.Message {
	case "Stack with id " + stack + " does not exist", "Stack '" + stack + "' does not exist", "Stack [" + stack + "] does not exist":
		return failure.Code == "ValidationError"
	case "Resource " + resource + " does not exist for stack " + stack:
		return resource != "" && failure.Code == "ValidationError"
	case "ChangeSet [" + change + "] does not exist":
		return change != "" && failure.Code == "ChangeSetNotFound"
	}
	return false
}

// guardUpdate refuses an update that would undo what Tenka did for a stack
// under an earlier policy. It is for a simulator that prepares no template. It
// returns the template of the request if it had to read it.
func (e *localEmulator) guardUpdate(ctx context.Context, caller signer, region string, form url.Values) ([]byte, error) {
	if !updatesStack(form) || !form.Has("TemplateBody") && !form.Has("TemplateURL") {
		return nil, nil
	}
	present, err := e.presentTemplate(ctx, region, cfnFields("GetTemplate", form.Get("StackName")))
	if err != nil || present == nil {
		return nil, err
	}
	if old, err := provision.Parse(present, region); err != nil || !old.Managed() {
		return nil, nil
	}
	source, _, err := e.namedTemplate(ctx, caller, region, form)
	if err != nil {
		return nil, err
	}
	template, err := provision.Parse(source, region)
	if err == nil {
		err = template.Succeed(present, nil)
	}
	return source, err
}

// render returns nil when the emulator can use the template as it is.
func (s *stackProvisioner) render(ctx context.Context, region, stack string, source []byte, input stackInput) ([]byte, error) {
	local, err := s.zones.localize(ctx, source)
	if err != nil {
		return nil, err
	}
	zoned := !bytes.Equal(local, source)
	template, err := provision.Parse(local, region)
	if errors.Is(err, provision.ErrDuplicate) || errors.Is(err, provision.ErrUnsupported) {
		return nil, err
	}
	if err != nil {
		// The emulator refuses it too, and owns the error.
		return nil, nil
	}
	template.Keep(source)
	if err := template.CheckMetadata(); err != nil {
		return nil, err
	}
	if template.Nested() {
		return nil, errors.New("tenka cannot provision resources inside a nested stack. Give every resource type to aws or flatten the stack")
	}
	var present []byte
	deep := s.provisions(provision.PathType) && template.HasDeepPaths()
	images := s.images != nil && s.egress != nil && template.HasImages(s.types)
	if input.update && (template.Succeeds() || deep || images || s.provisions(stackProject) && template.Has(stackProject)) {
		if present, err = s.emulator.presentTemplate(ctx, region, cfnFields("GetTemplate", stack)); err != nil {
			return nil, err
		}
	}
	if present != nil && template.Succeeds() {
		if err := template.Succeed(present, s.types); err != nil {
			return nil, err
		}
	}
	custom, err := template.Custom(s.types)
	if err != nil {
		return nil, err
	}
	replacements := provision.Replacements{}
	for _, arn := range template.External(s.types) {
		local, err := s.supply(ctx, region, arn)
		if err != nil {
			return nil, err
		}
		if local != "" {
			replacements[arn] = local
		}
	}
	layers := map[string]string{}
	for _, name := range template.CompatLayers(s.types) {
		source := name
		if s.egress != nil && name == provision.NodeLayer {
			if err := s.egress.open(ctx, region); err != nil {
				return nil, err
			}
			source = provision.EgressLayer
		}
		if layers[name], err = s.supply(ctx, region, source); err != nil {
			return nil, err
		}
	}
	var functions []provision.ImageFunction
	account := ""
	if images {
		if account, err = s.emulator.account(ctx, region); err != nil {
			return nil, err
		}
		if functions, err = s.imageFunctions(ctx, region, account, stack, template, present, input); err != nil {
			return nil, err
		}
	}
	adapted := template.Adapt(s.types, layers)
	replaced, err := s.prepareImages(ctx, region, account, functions)
	if err != nil {
		return nil, err
	}
	connected, err := s.connectBuilds(ctx, region, template)
	if err != nil {
		return nil, err
	}
	dropped, err := template.DropRuleVersions(s.types, func(version provision.RuleVersion) (bool, error) {
		return s.lacksRuleVersion(ctx, region, version)
	})
	if err != nil {
		return nil, err
	}
	counted := template.CountLocalHosts(s.types)
	typed, err := template.TypeProjects(s.types, func() (provision.Values, error) {
		if present == nil {
			return template.Values(input.given, input.kept), nil
		}
		values, hidden, err := s.parameters(ctx, region, stack)
		if err != nil {
			return provision.Values{}, err
		}
		maps.Copy(values, input.given)
		return template.Values(values, hidden), nil
	})
	if err != nil {
		return nil, err
	}
	if present != nil && s.provisions(stackWebACL) && template.Has(stackWebACL) {
		changed, err := s.keepWebACLs(ctx, region, stack, template, present, input)
		if err != nil {
			return nil, err
		}
		custom = append(custom, changed...)
	}
	if present != nil {
		changed, err := s.keepIndexes(ctx, region, stack, template, present, input)
		if err != nil {
			return nil, err
		}
		custom = append(custom, changed...)
	}
	unchanged := !zoned && !adapted && !replaced && !connected && !dropped && !counted && !typed && len(custom) == 0 && len(replacements) == 0
	// Do not rewrite expressions belonging to a prepared helper. In
	// particular a Lambda stand-in keeps its ZipFile in a structured Join.
	folded := unchanged && !s.disableFolding && len(source) > inlineTemplateLimit && template.FoldStrings()
	if unchanged && !folded {
		if present == nil || !deep {
			return nil, nil
		}
		return s.keepParents(ctx, region, stack, template, present, nil, input)
	}
	topic := ""
	if len(custom) != 0 {
		// The topic can come later. Nobody needs it before the stack begins.
		account, err := s.emulator.account(ctx, region)
		if err != nil {
			return nil, err
		}
		topic = "arn:aws:sns:" + region + ":" + account + ":" + provisionName
	}
	rendered, err := template.Render(s.types, replacements, custom, topic, stack, s.emulator.secret)
	// An optional optimization must not push an otherwise valid S3
	// template over the size limit when we attach the original.
	if folded && err != nil && len(rendered) > 1<<20 {
		rendered, err = nil, nil
	}
	if err != nil || present == nil || !deep {
		return rendered, err
	}
	return s.keepParents(ctx, region, stack, template, present, rendered, input)
}

// keepParents completes the template of an update for a stack with paths that
// the emulator cannot plan. rendered is what the update would send without it,
// or nil for the source. If the stack has just that already, it stays without
// the change, so that CloudFormation still answers that there is none.
func (s *stackProvisioner) keepParents(ctx context.Context, region, stack string, template *provision.Template, present, rendered []byte, input stackInput) ([]byte, error) {
	if len(input.given) == 0 && (bytes.Equal(rendered, present) || rendered == nil && template.Is(present)) {
		return rendered, nil
	}
	ids, err := s.emulator.stackIDs(ctx, region, stack, func(resource stackResource) string {
		if resource.Type != provision.PathType {
			return ""
		}
		return resource.Physical
	})
	if err != nil {
		return nil, err
	}
	if kept, err := template.KeepParents(present, ids); err != nil || !kept {
		return rendered, err
	}
	return template.Render(s.types, nil, nil, "", stack, s.emulator.secret)
}

// stackIDs returns what name makes of the resources that the stack has, by
// logical ID. It leaves out those that get no name.
func (e *localEmulator) stackIDs(ctx context.Context, region, stack string, name func(stackResource) string) (map[string]string, error) {
	ids := map[string]string{}
	question := cfnFields("ListStackResources", stack)
	for seen := map[string]bool{}; ; {
		data, status, err := e.query(ctx, region, "cloudformation", question)
		var answer struct {
			Result *struct {
				Resources []stackResource `xml:"StackResourceSummaries>member"`
				NextToken string
			} `xml:"ListStackResourcesResult"`
		}
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK || xml.Unmarshal(data, &answer) != nil || answer.Result == nil || seen[answer.Result.NextToken] {
			return nil, fmt.Errorf("cannot read the resources of the stack %s (HTTP %d)", stack, status)
		}
		for _, resource := range answer.Result.Resources {
			if id := name(resource); id != "" && strings.HasSuffix(resource.Status, "_COMPLETE") && resource.Status != "DELETE_COMPLETE" {
				ids[resource.Logical] = id
			}
		}
		next := answer.Result.NextToken
		if next == "" {
			return ids, nil
		}
		seen[next] = true
		question.Set("NextToken", next)
	}
}

// connectBuilds prepares what Tenka needs to run the builds of a stack: tasks
// of state machines, and roles that this simulator assumes for a build.
func (s *stackProvisioner) connectBuilds(ctx context.Context, region string, template *provision.Template) (bool, error) {
	changed, err := template.AdaptStateMachines(s.types, func() (string, error) {
		if s.builds == nil {
			return "", errors.New("a state machine can start a build only when tenka serves codebuild")
		}
		return s.builds.open(ctx, region)
	})
	if err != nil || s.builds == nil {
		return changed, err
	}
	trusted, err := template.TrustBuilder(s.types, func() (string, error) { return s.builds.identity(ctx, region) })
	return changed || trusted, err
}

// supply returns the local ARN for content the emulator lacks, or "" when
// the emulator has it. Each call reads the present content on both sides, so a
// long-running process decides like a new one.
func (s *stackProvisioner) supply(ctx context.Context, region, arn string) (string, error) {
	release, err := s.supplying.write(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	archive, err := provision.CompatLayer(arn)
	switch {
	case err != nil:
		return "", err
	case archive != nil:
		return s.publishLayer(ctx, region, arn, arn, archive)
	case strings.HasPrefix(arn, "arn:aws:iam::"):
		return s.supplyPolicy(ctx, region, arn)
	}
	return s.supplyLayer(ctx, region, arn)
}

// found asks the emulator for a managed policy.
func (s *stackProvisioner) found(ctx context.Context, region, arn string) (bool, error) {
	data, status, err := s.emulator.query(ctx, region, "iam", iamForm("GetPolicy", "PolicyArn", arn))
	var policy struct {
		ARN string `xml:"GetPolicyResult>Policy>Arn"`
	}
	switch {
	case err != nil:
		return false, err
	case status == http.StatusNotFound:
		return false, nil
	case status == http.StatusOK && xml.Unmarshal(data, &policy) == nil && policy.ARN == arn:
		return true, nil
	}
	return false, fmt.Errorf("cannot look up %s in the AWS Emulator (HTTP %d)", arn, status)
}

// layerVersion is what Lambda answers about one version of a layer.
type layerVersion struct {
	LayerVersionArn string
	Content         struct{ CodeSha256 []byte }
}

// layerDigest returns the SHA-256 of a layer version, or nil if the emulator
// does not have it. Lambda also refuses a layer of an account that it does not
// know. A refusal for the own account says nothing about the layer.
func (s *stackProvisioner) layerDigest(ctx context.Context, region, arn string) ([]byte, error) {
	data, status, err := s.emulator.rest(ctx, region, "lambda", http.MethodGet, "/2018-10-31/layers", url.Values{"find": {"LayerVersion"}, "Arn": {arn}}, nil)
	var layer layerVersion
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, nil
	case status == http.StatusOK && json.Unmarshal(data, &layer) == nil && layer.LayerVersionArn == arn && len(layer.Content.CodeSha256) == sha256.Size:
		return layer.Content.CodeSha256, nil
	case status == http.StatusBadRequest || status == http.StatusForbidden:
		if account, err := s.emulator.account(ctx, region); err != nil || account != strings.Split(arn, ":")[4] {
			return nil, err
		}
	}
	return nil, fmt.Errorf("cannot look up %s in the AWS Emulator (HTTP %d)", arn, status)
}

func iamForm(action string, pairs ...string) url.Values {
	form := url.Values{"Action": {action}, "Version": {routeVersions["iam"]}}
	for i := 0; i < len(pairs); i += 2 {
		form.Set(pairs[i], pairs[i+1])
	}
	return form
}

func (s *stackProvisioner) supplyPolicy(ctx context.Context, region, arn string) (string, error) {
	if found, err := s.found(ctx, region, arn); err != nil || found {
		return "", err
	}
	builtin, ok := iamBuiltinByARN(arn)
	if !ok {
		return "", fmt.Errorf("neither emulator has the AWS managed policy %s", arn)
	}
	// Policy names are unique in an account whatever their path, so the copy
	// needs a name that a team would not choose.
	name := "tenka." + builtin.name
	id := region + " " + arn
	if local := s.local[id]; local != "" {
		// Somebody can have changed or deleted the copy. The steps below find out.
		if document, err := s.emulator.policyDocument(ctx, region, local); err == nil && sameJSON(document, builtin.document) {
			return local, nil
		}
	}
	account, err := s.emulator.account(ctx, region)
	if err != nil {
		return "", err
	}
	local := "arn:aws:iam::" + account + ":policy" + localPolicyPath + name
	failed := fmt.Errorf("cannot copy %s to the AWS Emulator", arn)
	data, status, err := s.emulator.query(ctx, region, "iam", iamForm("CreatePolicy", "Path", localPolicyPath, "PolicyName", name, "PolicyDocument", builtin.document,
		"Description", "Local copy of "+arn))
	if err != nil {
		return "", err
	}
	if status == http.StatusOK {
		var created struct {
			ARN string `xml:"CreatePolicyResult>Policy>Arn"`
		}
		if xml.Unmarshal(data, &created) != nil || created.ARN != local {
			return "", failed
		}
		s.local[id] = local
		return local, nil
	}
	if status != http.StatusConflict {
		return "", failed
	}
	// An earlier process made the copy. Confirm it before using its ARN.
	document, err := s.emulator.policyDocument(ctx, region, local)
	if err != nil {
		return "", fmt.Errorf("cannot compare %s: %w", local, err)
	}
	if !sameJSON(document, builtin.document) {
		return "", fmt.Errorf("%s exists with different permissions. Delete it and retry", local)
	}
	s.local[id] = local
	return local, nil
}

// account returns the account of this simulator in the AWS Emulator.
func (e *localEmulator) account(ctx context.Context, region string) (string, error) {
	data, status, err := e.query(ctx, region, "sts", url.Values{"Action": {"GetCallerIdentity"}, "Version": {routeVersions["sts"]}})
	var identity struct {
		Account string `xml:"GetCallerIdentityResult>Account"`
	}
	if err != nil || status != http.StatusOK || xml.Unmarshal(data, &identity) != nil || !stsAccount.MatchString(identity.Account) {
		return "", errors.New("cannot read the AWS Emulator account")
	}
	return identity.Account, nil
}

// sameJSON compares two policy documents. IAM reads a list of one item like the
// item.
func sameJSON(left, right string) bool {
	var a, b any
	return json.Unmarshal([]byte(left), &a) == nil && json.Unmarshal([]byte(right), &b) == nil && reflect.DeepEqual(single(a), single(b))
}

func single(value any) any {
	switch value := value.(type) {
	case []any:
		if len(value) == 1 {
			return single(value[0])
		}
		for i := range value {
			value[i] = single(value[i])
		}
	case map[string]any:
		for key := range value {
			value[key] = single(value[key])
		}
	}
	return value
}

func (s *stackProvisioner) supplyLayer(ctx context.Context, region, arn string) (string, error) {
	name := layerVersionARN.FindStringSubmatch(arn)
	if name == nil {
		return "", nil // Not a layer version. The emulator owns the error.
	}
	if digest, err := s.layerDigest(ctx, region, arn); err != nil || digest != nil {
		return "", err
	}
	archive, err := s.layerContent(ctx, arn)
	if err == nil {
		archive, err = provision.PortableLayer(archive)
	}
	if err == nil && len(archive) > layerArchiveLimit {
		err = fmt.Errorf("the archive of the layer %s exceeds 50 MiB after its native module was replaced", arn)
	}
	if err != nil {
		return "", err
	}
	return s.publishLayer(ctx, region, name[1], arn, archive)
}

// layerContent returns the zip file of a layer version that the AWS Emulator
// lacks. The file that the operator names comes first.
func (s *stackProvisioner) layerContent(ctx context.Context, arn string) ([]byte, error) {
	if path := s.layers[arn]; path != "" {
		return readLayerArchive(path)
	}
	missing := "the AWS Emulator does not have the layer " + arn
	if s.public == nil {
		return nil, errors.New(missing + ". Supply its zip file with --aws-lambda-layer, or let the simulator prepare public layers with --aws-support-dir")
	}
	archive, err := s.public.Archive(ctx, arn)
	if errors.Is(err, publiclayer.ErrUnknown) {
		return nil, fmt.Errorf("%s, and %w. Supply its zip file with --aws-lambda-layer", missing, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s, and %w", missing, err)
	}
	return archive, nil
}

// publishLayer returns the version of a layer that holds archive, a local copy
// of source. It reuses a version from an earlier call or start, and publishes
// only after it has read every version that could be the same.
func (s *stackProvisioner) publishLayer(ctx context.Context, region, name, source string, archive []byte) (string, error) {
	account, err := s.emulator.account(ctx, region)
	if err != nil {
		return "", err
	}
	own := func(arn string) bool {
		return layerVersionARN.MatchString(arn) && strings.HasPrefix(arn, "arn:aws:lambda:"+region+":"+account+":layer:"+name+":")
	}
	digest := sha256.Sum256(archive)
	description := "Local copy of " + source + " sha256:" + hex.EncodeToString(digest[:8])
	layerPath := "/2018-10-31/layers/" + name + "/versions"
	read := map[string]bool{"": true}
	for marker := (url.Values{}); ; {
		data, status, err := s.emulator.rest(ctx, region, "lambda", http.MethodGet, layerPath, marker, nil)
		if err != nil {
			return "", err
		}
		var versions struct {
			NextMarker    string
			LayerVersions []struct{ LayerVersionArn, Description string }
		}
		// A layer without a version, or an unknown one, has an empty list.
		if status != http.StatusOK || json.Unmarshal(data, &versions) != nil || versions.LayerVersions == nil {
			return "", fmt.Errorf("cannot list the versions of the layer %s in the AWS Emulator (HTTP %d)", name, status)
		}
		for _, version := range versions.LayerVersions {
			if !own(version.LayerVersionArn) {
				return "", fmt.Errorf("the AWS Emulator lists %q as a version of the layer %s", version.LayerVersionArn, name)
			}
			if version.Description != description {
				continue
			}
			// Anyone who may publish layers can copy the description. The version
			// can also have been deleted since the list was read.
			content, err := s.layerDigest(ctx, region, version.LayerVersionArn)
			if err != nil {
				return "", err
			}
			if bytes.Equal(content, digest[:]) {
				return version.LayerVersionArn, nil
			}
		}
		more := versions.NextMarker
		if more == "" {
			break
		}
		if read[more] {
			return "", fmt.Errorf("the versions of the layer %s in the AWS Emulator have no last page", name)
		}
		read[more] = true
		marker.Set("Marker", more)
	}
	body, err := json.Marshal(map[string]any{"Description": description, "Content": map[string]string{"ZipFile": base64.StdEncoding.EncodeToString(archive)}})
	if err != nil {
		return "", err
	}
	data, status, err := s.emulator.rest(ctx, region, "lambda", http.MethodPost, layerPath, nil, body)
	if err != nil {
		return "", err
	}
	if status == http.StatusRequestEntityTooLarge {
		return "", fmt.Errorf("the AWS Emulator refused the archive of the layer %s because it is too large (%d bytes)", source, len(archive))
	}
	var published layerVersion
	if status != http.StatusCreated || json.Unmarshal(data, &published) != nil || !own(published.LayerVersionArn) || !bytes.Equal(published.Content.CodeSha256, digest[:]) {
		return "", fmt.Errorf("cannot publish the layer %s to the AWS Emulator (HTTP %d)", source, status)
	}
	return published.LayerVersionArn, nil
}

// query and rest are bounded operator calls to the pinned emulator.
func (e *localEmulator) query(ctx context.Context, region, service string, form url.Values) ([]byte, int, error) {
	return readEmulator(e.invoke(ctx, region, service, http.MethodPost, "/", "application/x-www-form-urlencoded", "", []byte(form.Encode())))
}

func (e *localEmulator) rest(ctx context.Context, region, service, method, path string, query url.Values, body []byte) ([]byte, int, error) {
	return readEmulator(e.signed(ctx, signer{e.key, e.secret, ""}, region, service, method, path, query, body))
}

func readEmulator(response *http.Response, err error) ([]byte, int, error) {
	return readEmulatorObject(response, err, routeObjectLimit)
}

func readEmulatorObject(response *http.Response, err error, limit int64) ([]byte, int, error) {
	if err != nil {
		return nil, 0, fmt.Errorf("the AWS Emulator is unavailable: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit || response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, 0, errors.New("invalid AWS Emulator response")
	}
	return data, response.StatusCode, nil
}

// signed composes a new request for one identity. No caller header is copied.
func (e *localEmulator) signed(ctx context.Context, as signer, region, service, method, path string, query url.Values, body []byte) (*http.Response, error) {
	headers := http.Header{}
	if body != nil && service != "s3" {
		media := "application/json"
		if service == "cloudformation" {
			media = "application/x-www-form-urlencoded; charset=utf-8"
		}
		headers.Set("Content-Type", media)
	}
	return e.signedWith(ctx, as, region, service, method, path, query, headers, body)
}

func (e *localEmulator) signedWith(ctx context.Context, as signer, region, service, method, path string, query url.Values, headers http.Header, body []byte) (*http.Response, error) {
	if dotSegment(path) {
		return nil, errors.New("a path with a dot segment is not signed")
	}
	now := time.Now().UTC()
	signature := sdkSignature{service: service, region: region, date: now.Format("20060102")}
	signature.scope = signature.date + "/" + region + "/" + service + "/aws4_request"
	headers.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	if as.token != "" {
		headers.Set("X-Amz-Security-Token", as.token)
	}
	signature.headers = strings.ToLower(strings.Join(slices.Sorted(maps.Keys(headers)), ";"))
	return e.sendAs(ctx, as, signature, method, path, strings.ReplaceAll(query.Encode(), "+", "%20"), headers, body)
}

// dotSegment finds "." and ".." in a path. A server that resolves them applies
// a signed request to another resource, such as an object in another bucket.
// Names in a path can come from a function, a template or an archive.
func dotSegment(path string) bool {
	return slices.ContainsFunc(strings.Split(path, "/"), func(part string) bool { return part == "." || part == ".." })
}

// templateObject is an S3 object named by a TemplateURL.
type templateObject struct {
	bucket, key, version string
	host                 string
	pathStyle            bool
}

var s3Host = regexp.MustCompile(`^(?:([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.)?s3(?:[.-][a-z0-9-]+)?\.amazonaws\.com$`)

func parseTemplateURL(location string) (templateObject, error) {
	invalid := ssmFailure{"ValidationError", "TemplateURL must name an object in Amazon S3."}
	u, err := url.Parse(location)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || len(location) > 5120 {
		return templateObject{}, invalid
	}
	query, err := url.ParseQuery(u.RawQuery)
	object := templateObject{host: u.Host, version: query.Get("versionId")}
	if err != nil || query.Has("versionId") && (len(query["versionId"]) != 1 || object.version == "") {
		return templateObject{}, invalid // It would name another version than the caller's.
	}
	query.Del("versionId")
	path := strings.TrimPrefix(u.Path, "/")
	match := s3Host.FindStringSubmatch(u.Host)
	host, _, splitErr := net.SplitHostPort(u.Host)
	switch {
	case match != nil && match[1] != "":
		object.bucket, object.key = match[1], path
	case match != nil, splitErr == nil && host == "127.0.0.1":
		object.pathStyle = true
		object.bucket, object.key, _ = strings.Cut(path, "/")
	}
	if dotSegment(object.key) {
		return templateObject{}, invalid
	}
	if len(query) != 0 || !ValidBucket(object.bucket) || object.key == "" || len(object.key) > 1000 || !plainObjectPath.MatchString("/"+object.bucket+"/"+object.key) || strings.Contains(object.key, "//") {
		return templateObject{}, invalid
	}
	return object, nil
}

func (o templateObject) path() string { return "/" + o.bucket + "/" + o.key }

func (o templateObject) url() string {
	if o.pathStyle {
		return "https://" + o.host + o.path()
	}
	return "https://" + o.host + "/" + o.key
}

// readObject uses the caller's identity, so the preparation cannot reveal or
// deploy a template that the caller may not read.
func (e *localEmulator) readObject(ctx context.Context, caller signer, region string, object templateObject) ([]byte, error) {
	query := url.Values{}
	if object.version != "" {
		query.Set("versionId", object.version)
	}
	data, status, err := readEmulator(e.signed(ctx, caller, region, "s3", http.MethodGet, object.path(), query, nil))
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusForbidden:
		return nil, ssmFailure{"ValidationError", "S3 error: Access Denied"}
	case status != http.StatusOK:
		return nil, ssmFailure{"ValidationError", "S3 error: The template object is unavailable."}
	}
	return data, nil
}

// writeObject stores the prepared copy next to the original. The caller
// reads it back through CloudFormation under its own bucket permissions.
func (e *localEmulator) writeObject(ctx context.Context, region string, object templateObject, data []byte) error {
	_, status, err := readEmulator(e.signed(ctx, signer{e.key, e.secret, ""}, region, "s3", http.MethodPut, object.path(), nil, data))
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return ssmFailure{"ValidationError", "Cannot store the prepared template next to the original."}
	}
	return nil
}

// verify checks a role's signature before any operator call is made for it.
// The issuer verifies the forwarded request again and evaluates its policy.
func (c signer) verify(r *http.Request, sig sdkSignature, body []byte, now time.Time) bool {
	stamp := r.Header.Get("X-Amz-Date")
	path, query, ok := canonicalTarget(sig.service, r.URL)
	if !ok || c.secret == "" || signedNow(stamp, sig.date, now) != nil {
		return false
	}
	expected := signatureMAC(sig, c.secret, stamp, r.Method, path, query, signedHeaderBlock(r, strings.Split(sig.headers, ";")), payloadHash(body))
	provided, err := hex.DecodeString(sig.signature)
	return err == nil && hmac.Equal(provided, expected)
}

// restoreTemplate returns the response to a GetTemplate question. The stage
// Processed shows what the stack really has, so its text stays, with the resources
// of Tenka. The stage Original, and a question without a stage, get the caller's own
// text if the operator's key sealed the prepared one. A transform changes the
// prepared text, so its seal fits only the one of the original stage. Without a
// stage, the caller asks for that one, too.
func (e *localEmulator) restoreTemplate(ctx context.Context, region string, question url.Values, response []byte) ([]byte, error) {
	if question.Get("TemplateStage") == "Processed" {
		return response, nil
	}
	text, start, stop := templateBody(response)
	source, sealed := provision.Original(text, e.secret)
	if !sealed && !question.Has("TemplateStage") && provision.Prepared(text) {
		// The caller may read this template: AWS has one permission for both stages. A
		// condition in it can be one that the emulator does not evaluate.
		question.Set("TemplateStage", "Original")
		answer, status, err := readEmulator(e.signed(ctx, signer{e.key, e.secret, ""}, region, "cloudformation", http.MethodPost, "/", nil, []byte(question.Encode())))
		if err != nil || status != http.StatusOK {
			return nil, fmt.Errorf("cannot read the original template: HTTP %d, %v", status, err)
		}
		text, _, _ = templateBody(answer)
		source, sealed = provision.Original(text, e.secret)
	}
	if !sealed {
		return response, nil
	}
	return slices.Concat(response[:start], []byte(xmlText(string(source))), response[stop:]), nil
}

// templateBody returns the template in a GetTemplate response, if there is one,
// and where its text starts and stops.
func templateBody(response []byte) (text []byte, start, stop int) {
	const open, end = "<TemplateBody>", "</TemplateBody>"
	start, stop = bytes.Index(response, []byte(open)), bytes.LastIndex(response, []byte(end))
	var body struct {
		Text string `xml:",chardata"`
	}
	if start < 0 || stop < start+len(open) || xml.Unmarshal(response[start:stop+len(end)], &body) != nil {
		return nil, 0, 0
	}
	return []byte(body.Text), start + len(open), stop
}

// DisableStackFolding leaves large template expressions for the emulator.
func (routes *ServiceRoutes) DisableStackFolding() {
	if routes != nil && routes.provisioner != nil {
		routes.provisioner.disableFolding = true
	}
}
