package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

// emulatorPools lets Tenka's SAML sign-in use the user pools of the AWS
// Emulator, which keeps the users, the clients and the tokens. Its calls wait
// for a turn like the ones of any other caller.
type emulatorPools struct{ emulator *localEmulator }

// reservedPools are the pools for the holder of the gate, who would wait for
// itself otherwise. Only Reserve and RestorePools create them.
type reservedPools struct{ emulator *localEmulator }

func (p emulatorPools) Pool(ctx context.Context, operation string, input, output any) error {
	release, err := p.emulator.pools.read(ctx)
	if err != nil {
		return errors.Join(cognitoidp.ErrPoolsReserved, err)
	}
	defer release()
	return reservedPools(p).Pool(ctx, operation, input, output)
}

func (p emulatorPools) Reserve(ctx context.Context) (cognitoidp.ReservedPools, func(), error) {
	release, err := p.emulator.pools.write(ctx)
	if err != nil {
		return nil, nil, errors.Join(cognitoidp.ErrPoolsReserved, err)
	}
	return reservedPools(p), release, nil
}

func (p reservedPools) Pool(ctx context.Context, operation string, input, output any) error {
	err := p.emulator.jsonCall(ctx, browserRegion, "cognito-idp", cognitoMedia, operation, input, output)
	var failure emulatorFailure
	if errors.As(err, &failure) {
		return fmt.Errorf("%s: %w", operation, cognitoidp.OwnerFailure{Code: failure.code, Message: failure.message})
	}
	return err
}

func (p emulatorPools) Trigger(ctx context.Context, function string, event []byte) ([]byte, bool, error) {
	// arn:aws:lambda:region:account:function:name[:qualifier]
	parts := strings.Split(function, ":")
	if len(parts) != 7 && len(parts) != 8 || parts[2] != "lambda" || parts[3] != browserRegion || parts[5] != "function" {
		return nil, false, errors.New("a user pool trigger names no local function")
	}
	query := url.Values{}
	if len(parts) == 8 {
		query.Set("Qualifier", parts[7])
	}
	response, err := p.emulator.signed(ctx, signer{p.emulator.key, p.emulator.secret, ""}, parts[3], "lambda", http.MethodPost, "/2015-03-31/functions/"+parts[6]+"/invocations", query, event)
	if err != nil {
		return nil, false, errors.New("the AWS Emulator is unavailable")
	}
	failed := response.Header.Get("X-Amz-Function-Error") != ""
	answer, status, err := readEmulator(response, nil)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("a user pool trigger did not run: status %d", status)
	}
	return answer, failed, err
}

// SignIn fills in the owner's sign-in page as a browser does. Only a complete
// page and an answer with exactly one address count.
func (p reservedPools) SignIn(ctx context.Context, domain string, query, form url.Values) (*url.URL, error) {
	address := "https://" + p.emulator.host + "/" + domain + "/login"
	send := func(method, body string, status int) (http.Header, []byte, error) {
		request, err := http.NewRequestWithContext(ctx, method, address+"?"+query.Encode(), strings.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		if body != "" {
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		response, err := p.emulator.transport.RoundTrip(request)
		if err != nil {
			return nil, nil, errors.New("the AWS Emulator is unavailable")
		}
		defer response.Body.Close()
		content, err := io.ReadAll(io.LimitReader(response.Body, routeObjectLimit+1))
		if err != nil || len(content) > routeObjectLimit {
			return nil, nil, errors.New("the AWS Emulator's sign-in page is incomplete")
		}
		if response.StatusCode != status {
			return nil, nil, fmt.Errorf("the AWS Emulator's sign-in page answered with status %d", response.StatusCode)
		}
		return response.Header, content, nil
	}
	_, page, err := send(http.MethodGet, "", http.StatusOK)
	if err != nil {
		return nil, err
	}
	filled, err := loginFields(page, address, query)
	if err != nil {
		return nil, err
	}
	maps.Copy(filled, form)
	header, _, err := send(http.MethodPost, filled.Encode(), http.StatusFound)
	if err != nil {
		return nil, err
	}
	targets := header.Values("Location")
	if len(targets) != 1 {
		return nil, fmt.Errorf("the AWS Emulator's sign-in page named %d addresses instead of one", len(targets))
	}
	return url.Parse(targets[0])
}

// The part of HTML that loginFields reads. A start or end tag has quoted or
// plain attribute values. The elements and attributes are the ones that do not
// change what a browser sends, or that loginFields looks at.
var (
	pageTag       = regexp.MustCompile("^<(/?)([a-zA-Z][a-zA-Z0-9]*)((?:[\t\n\f ]+[^\t\n\f \"'<>/=]+(?:[\t\n\f ]*=[\t\n\f ]*(?:\"[^\"]*\"|'[^']*'|[^\t\n\f \"'<>=`]+))?)*)[\t\n\f ]*/?>")
	pageAttribute = regexp.MustCompile("([^\t\n\f \"'<>/=]+)(?:[\t\n\f ]*=[\t\n\f ]*(?:\"([^\"]*)\"|'([^']*)'|([^\t\n\f \"'<>=`]+)))?")
	pageReference = regexp.MustCompile(`&(amp|lt|gt|quot|#[0-9]+|#x[0-9a-fA-F]+);`)
	pageTextEnds  = map[string]*regexp.Regexp{
		"style": regexp.MustCompile(`(?i)</style[\t\n\f />]`),
		"title": regexp.MustCompile(`(?i)</title[\t\n\f />]`),
	}
	// loginControls are the controls that a user fills in or presses, by name.
	loginControls = map[string]string{"username": "text", "password": "password", "signInSubmitButton": "submit"}
)

const (
	pageElements   = " html head title meta link style body main header footer section div p span h1 h2 h3 h4 h5 h6 a label br hr img strong em b i small ul ol li form input "
	pageAttributes = " lang charset content rel href src alt id class for method action name type value autocomplete placeholder required autofocus "
)

func startsMarkup(c byte) bool {
	return c == '/' || c == '!' || c == '?' || 'a' <= c|0x20 && c|0x20 <= 'z'
}

// loginFields returns what a browser sends from a sign-in page besides the user
// name and the password. The page has one form, which posts to address and has
// each of the loginControls once. Its address names no parameter that the query
// lacks or has with another value. It can name fewer: the emulator leaves out
// lang and nonce. Every other control is hidden and has a name of its own. Any
// other page is refused, also one that a browser could send: a guess could send
// other fields.
func loginFields(page []byte, address string, query url.Values) (url.Values, error) {
	text := strings.ReplaceAll(strings.ReplaceAll(string(page), "\r\n", "\n"), "\r", "\n")
	unread := func(what string) (url.Values, error) {
		return nil, fmt.Errorf("the AWS Emulator's sign-in page has %s, which Tenka does not read", what)
	}
	if strings.ContainsRune(text, 0) {
		return unread("a NUL character")
	}
	fields, controls := url.Values{}, map[string]bool{}
	forms, open := 0, false
	for at := strings.IndexByte(text, '<'); at >= 0; at = strings.IndexByte(text, '<') {
		text = text[at:]
		if body, comment := strings.CutPrefix(text, "<!--"); comment {
			body, rest, closed := strings.Cut(body, "-->")
			if !closed || strings.HasPrefix(body, ">") || strings.HasPrefix(body, "->") || strings.Contains(body, "--!>") {
				return unread("an unclear comment")
			}
			text = rest
			continue
		}
		if len(text) >= 9 && strings.EqualFold(text[:9], "<!doctype") {
			_, rest, closed := strings.Cut(text, ">")
			if !closed {
				return unread("an unclosed doctype")
			}
			text = rest
			continue
		}
		// A "<" before anything else is text.
		if len(text) < 2 || !startsMarkup(text[1]) {
			text = text[1:]
			continue
		}
		tag := pageTag.FindStringSubmatch(text)
		if tag == nil {
			return unread("markup other than tags and comments")
		}
		text = text[len(tag[0]):]
		name := strings.ToLower(tag[2])
		if !strings.Contains(pageElements, " "+name+" ") {
			return unread("a <" + name + "> element")
		}
		if tag[1] == "/" {
			if name == "form" {
				if !open {
					return unread("the end of a form that is not open")
				}
				open = false
			}
			continue
		}
		attributes := map[string]string{}
		for _, attribute := range pageAttribute.FindAllStringSubmatch(tag[3], -1) {
			key, value := strings.ToLower(attribute[1]), attribute[2]+attribute[3]+attribute[4]
			if _, repeated := attributes[key]; repeated || !strings.Contains(pageAttributes, " "+key+" ") {
				return unread("a repeated or unknown attribute " + key)
			}
			if strings.Contains(pageReference.ReplaceAllString(value, ""), "&") {
				return unread("a character reference other than &amp; &lt; &gt; &quot; and a number")
			}
			attributes[key] = html.UnescapeString(value)
		}
		switch name {
		case "style", "title": // Their content is text up to the end tag.
			end := pageTextEnds[name].FindStringIndex(text)
			if end == nil {
				return unread("an unclosed <" + name + "> element")
			}
			text = text[end[0]:]
		case "form":
			action, named, _ := strings.Cut(attributes["action"], "?")
			others, err := url.ParseQuery(named)
			maps.DeleteFunc(others, func(name string, values []string) bool { return slices.Equal(values, query[name]) })
			if forms++; forms > 1 || action != address || err != nil || len(others) != 0 || !strings.EqualFold(attributes["method"], "post") {
				return unread("a form other than its login form")
			}
			open = true
		case "input":
			control := attributes["name"]
			if !open || control == "" || controls[control] || !strings.EqualFold(attributes["type"], cmp.Or(loginControls[control], "hidden")) {
				return unread("a control that no user fills in")
			}
			if controls[control] = true; control != "username" && control != "password" {
				fields.Set(control, attributes["value"])
			}
		}
	}
	if open || !controls["username"] || !controls["password"] || !controls["signInSubmitButton"] {
		return nil, errors.New("the AWS Emulator's sign-in page has no complete login form")
	}
	return fields, nil
}

var (
	importPause = 200 * time.Millisecond
	// importWait bounds each step of an import that no browser may interrupt.
	importWait = 10 * time.Second
)

// importRole lets an import write its log, which it cannot run without.
const (
	importRole    = "tenka-cognito-import"
	importPurpose = "Lets Tenka's SAML sign-in import users"
	importRights  = "log"
	importTrust   = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"cognito-idp.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	importPolicy  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:DescribeLogStreams","logs:PutLogEvents"],"Resource":"arn:aws:logs:*:*:log-group:/aws/cognito/*"}]}`
)

type importJob struct {
	JobId, UserPoolId, PreSignedUrl, Status  string
	ImportedUsers, SkippedUsers, FailedUsers *int
}

// ended reports whether this is a complete description of the final state of
// the job. A job that nobody has started is not at its end.
func (j importJob) ended(pool, job string) bool {
	return j.UserPoolId == pool && j.JobId == job && slices.Contains([]string{"Succeeded", "Failed", "Stopped", "Expired"}, j.Status) &&
		j.ImportedUsers != nil && j.SkippedUsers != nil && j.FailedUsers != nil
}

// added reports whether the job made its one user. Every end of a job is read
// here, so that a late or stopped one counts as much as one in time.
func (j importJob) added() (bool, error) {
	switch imported, skipped, failed := *j.ImportedUsers, *j.SkippedUsers, *j.FailedUsers; {
	case imported == 1 && skipped == 0 && failed == 0:
		return true, nil
	case imported == 0 && skipped != 0:
		return false, cognitoidp.OwnerFailure{Code: "UsernameExistsException", Message: "the user pool already has this user"}
	case imported == 0 && (j.Status == "Succeeded" || j.Status == "Failed"):
		return false, nil
	default:
		return false, fmt.Errorf("the import job ended as %s with %d users", j.Status, imported)
	}
}

// neverStarted recognizes the refusals that Cognito documents for the start of
// a job. After any other failure, also one without a name, the job can run.
func neverStarted(err error) bool {
	var refused cognitoidp.OwnerFailure
	return errors.Is(err, cognitoidp.ErrPoolsReserved) || errors.As(err, &refused) && slices.Contains([]string{
		"InvalidParameterException", "NotAuthorizedException", "PreconditionNotMetException", "ResourceNotFoundException", "TooManyRequestsException"}, refused.Code)
}

func (p emulatorPools) Import(ctx context.Context, pool string, file []byte) (added bool, err error) {
	role, err := p.importRole(ctx)
	if err != nil {
		return false, err
	}
	var answer struct{ UserImportJob importJob }
	if err := p.Pool(ctx, "CreateUserImportJob", map[string]string{"UserPoolId": pool, "JobName": "tenka-first-sign-in", "CloudWatchLogsRoleArn": role}, &answer); err != nil {
		return false, err
	}
	job := answer.UserImportJob.JobId
	if job == "" || answer.UserImportJob.UserPoolId != pool {
		return false, errors.New("the AWS Emulator did not name an import job of the user pool")
	}
	if err := p.upload(ctx, answer.UserImportJob.PreSignedUrl, file); err != nil {
		return false, err
	}
	// A browser that leaves must not make it uncertain whether the job runs.
	start, cancel := context.WithTimeout(context.WithoutCancel(ctx), importWait)
	defer cancel()
	err = p.Pool(start, "StartUserImportJob", map[string]string{"UserPoolId": pool, "JobId": job}, nil)
	if neverStarted(err) {
		return false, err
	}
	if err == nil {
		var done importJob
		if done, err = p.awaitImport(ctx, pool, job); err == nil {
			return done.added()
		}
	}
	// Nobody would wait for the user of a job that goes on.
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), importWait)
	defer cancel()
	added, failure := p.EndImport(stop, pool, job)
	if failure != nil {
		return false, errors.Join(err, failure)
	}
	return added, nil
}

func (p emulatorPools) EndImport(ctx context.Context, pool, job string) (added bool, err error) {
	// A start without an answer can still arrive, and a job that has not started
	// cannot be stopped. A job starts only once, so another start settles it.
	named := map[string]string{"UserPoolId": pool, "JobId": job}
	started := p.Pool(ctx, "StartUserImportJob", named, nil) // Refused if the job has started.
	stopped := p.Pool(ctx, "StopUserImportJob", named, nil)  // Refused if the job has ended.
	done, err := p.awaitImport(ctx, pool, job)
	var failure cognitoidp.OwnerFailure
	if errors.As(err, &failure) && failure.Code == "ResourceNotFoundException" {
		return false, err // Somebody has deleted the pool and its jobs.
	}
	if err != nil {
		return false, cognitoidp.UncertainImport{Job: job, Err: errors.Join(started, stopped, err)}
	}
	return done.added()
}

// awaitImport returns the job when it has ended.
func (p emulatorPools) awaitImport(ctx context.Context, pool, job string) (importJob, error) {
	for {
		var answer struct{ UserImportJob importJob }
		if err := p.Pool(ctx, "DescribeUserImportJob", map[string]string{"UserPoolId": pool, "JobId": job}, &answer); err != nil {
			return importJob{}, err
		}
		if answer.UserImportJob.ended(pool, job) {
			return answer.UserImportJob, nil
		}
		select {
		case <-ctx.Done():
			return importJob{}, ctx.Err()
		case <-time.After(importPause):
		}
	}
}

// upload stores a file at an address that the AWS Emulator has signed.
func (p emulatorPools) upload(ctx context.Context, address string, file []byte) error {
	target, err := url.Parse(address)
	if err != nil || target.Scheme != "https" || target.Host != p.emulator.host || target.User != nil {
		return errors.New("the AWS Emulator named another host for an import")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), bytes.NewReader(file))
	if err != nil {
		return err
	}
	request.Header.Set("X-Amz-Server-Side-Encryption", "aws:kms") // The address covers this header.
	if _, status, err := readEmulator(p.emulator.transport.RoundTrip(request)); err != nil || status != http.StatusOK {
		return errors.Join(err, fmt.Errorf("the AWS Emulator did not store an import (HTTP %d)", status))
	}
	return nil
}

// importRole returns the role that Tenka creates. The role is used only if it
// has exactly the trust and the rights that Tenka gives it, also right after
// its creation: somebody else can have changed it. It gets the rights only
// while it has Tenka's description and no rights at all.
func (p emulatorPools) importRole(ctx context.Context) (string, error) {
	create := iamForm("CreateRole", "RoleName", importRole, "AssumeRolePolicyDocument", importTrust, "Description", importPurpose)
	data, status, err := p.emulator.query(ctx, browserRegion, "iam", create)
	if err != nil {
		return "", err
	}
	var failure struct {
		Code string `xml:"Error>Code"`
	}
	if status != http.StatusOK && (xml.Unmarshal(data, &failure) != nil || failure.Code != "EntityAlreadyExists") {
		return "", fmt.Errorf("the AWS Emulator did not create the role %s (HTTP %d)", importRole, status)
	}
	var role struct {
		Name     string    `xml:"GetRoleResult>Role>RoleName"`
		ARN      string    `xml:"GetRoleResult>Role>Arn"`
		Trust    string    `xml:"GetRoleResult>Role>AssumeRolePolicyDocument"`
		Purpose  string    `xml:"GetRoleResult>Role>Description"`
		Boundary *struct{} `xml:"GetRoleResult>Role>PermissionsBoundary"`
	}
	if err := p.emulator.iam(ctx, browserRegion, iamForm("GetRole", "RoleName", importRole), &role); err != nil {
		return "", err
	}
	if role.Name != importRole || role.ARN == "" || role.Trust == "" {
		return "", fmt.Errorf("the AWS Emulator did not describe the role %s completely", importRole)
	}
	foreign := cognitoidp.Conflict("The role " + importRole + " is not as Tenka creates it, so Tenka does not use or change it. The first sign-in to a user pool with a PreSignUp trigger needs a role with this name. Find out who uses the present one.")
	// A list or a part of it that is missing does not say that there is no
	// policy.
	ask := func(answer any, operation string, pairs ...string) error {
		if err := p.emulator.ask(ctx, browserRegion, iamForm(operation, append([]string{"RoleName", importRole}, pairs...)...), answer); err != nil {
			return fmt.Errorf("cannot read the policies of the role %s: %w", importRole, err)
		}
		return nil
	}
	var inline struct {
		Names *list[string] `xml:"ListRolePoliciesResult>PolicyNames"`
		More  string        `xml:"ListRolePoliciesResult>IsTruncated"`
	}
	var attached struct {
		Policies *list[struct {
			ARN string `xml:"PolicyArn"`
		}] `xml:"ListAttachedRolePoliciesResult>AttachedPolicies"`
		More string `xml:"ListAttachedRolePoliciesResult>IsTruncated"`
	}
	if err := errors.Join(ask(&inline, "ListRolePolicies"), ask(&attached, "ListAttachedRolePolicies")); err != nil {
		return "", err
	}
	trust, err := url.PathUnescape(role.Trust)
	if err != nil || !sameJSON(trust, importTrust) || role.Boundary != nil || len(attached.Policies.Members) != 0 || attached.More != "false" || inline.More != "false" {
		return "", foreign
	}
	switch names := inline.Names.Members; {
	case len(names) == 1 && names[0] == importRights:
		var policy struct {
			Role     string `xml:"GetRolePolicyResult>RoleName" asks:"RoleName"`
			Name     string `xml:"GetRolePolicyResult>PolicyName" asks:"PolicyName"`
			Document string `xml:"GetRolePolicyResult>PolicyDocument"`
		}
		if err := ask(&policy, "GetRolePolicy", "PolicyName", importRights); err != nil {
			return "", err
		}
		if document, err := url.PathUnescape(policy.Document); err != nil || !sameJSON(document, importPolicy) {
			return "", foreign
		}
		return role.ARN, nil
	case len(names) != 0 || role.Purpose != importPurpose:
		return "", foreign
	}
	rights := iamForm("PutRolePolicy", "RoleName", importRole, "PolicyName", importRights, "PolicyDocument", importPolicy)
	return role.ARN, p.emulator.iam(ctx, browserRegion, rights, &struct{}{})
}

// ConfigureFederation names the CA files for providers' metadata addresses.
func (r *ServiceRoutes) ConfigureFederation(authorities []string) error {
	if len(authorities) == 0 {
		return nil
	}
	if !r.FederationEnabled() {
		return errors.New("--aws-saml-metadata-ca requires --aws-route cognito.federation=tenka or a policy that lets tenka expose cognito.federation")
	}
	r.metadataCAs = authorities
	return nil
}

// LinkInvitedUsers lets the federated sign-in link an identity to an invited
// user. Call it before OpenFederatedSignIn.
func (r *ServiceRoutes) LinkInvitedUsers(report func(cognitoidp.Link)) { r.linked = report }

// LinksInvitedUsers reports whether LinkInvitedUsers has been called.
func (r *ServiceRoutes) LinksInvitedUsers() bool { return r.linked != nil }

// OpenFederatedSignIn creates Tenka's SAML service provider for origin.
func (r *ServiceRoutes) OpenFederatedSignIn(origin string) (http.Handler, error) {
	if !r.FederationEnabled() {
		return nil, errors.New("the delegation leaves the federated sign-in to the AWS Emulator")
	}
	signIn, err := cognitoidp.NewFederatedSignIn(emulatorPools{r.emulator}, origin, metadataAuthorities(func() []string { return append(slices.Clone(r.metadataCAs), r.entra.authorities()...) }))
	if err != nil {
		return nil, err
	}
	if r.linked != nil {
		signIn.LinkInvited(r.linked)
	}
	r.signIn, r.signInOrigin = signIn, origin
	return signIn, nil
}

// EmulatorOrigin is the endpoint of the AWS Emulator, whose user pools the
// federated sign-in serves.
func (r *ServiceRoutes) EmulatorOrigin() string { return "https://" + r.emulator.host }

func (r *ServiceRoutes) FederationEnabled() bool { return r != nil && r.federation }

// signingCertificate returns the answer that replaces an answer of the AWS
// Emulator, or nil. The certificate verifies Tenka's SAML requests. The
// emulator's own belongs to a key that signs nothing. The emulator decides
// first whether the caller and the pool are valid.
func (r *ServiceRoutes) signingCertificate(target string, status int) []byte {
	if r.signIn == nil || status != http.StatusOK || target != routeTargets["cognito-idp"]+"GetSigningCertificate" {
		return nil
	}
	answer, err := json.Marshal(map[string]string{"Certificate": r.signIn.SigningCertificate()})
	if err != nil {
		return nil
	}
	return answer
}

// RestorePools repairs the pools that an earlier process left while a sign-in
// had lifted their MFA requirement. Until it has seen every pool, requests to
// the user pools wait. Call it before a listener opens.
func (r *ServiceRoutes) RestorePools() error {
	if r == nil || r.emulator == nil || !r.external["cognito-idp"] {
		return nil
	}
	release, err := r.emulator.pools.write(context.Background())
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	r.stopRestoring = stop
	r.restoring.Go(func() {
		defer release()
		restored := map[string]bool{}
		cognitoidp.Retry(ctx, func(ctx context.Context) error { return r.emulator.restorePools(ctx, restored) })
	})
	return nil
}

// restoreStep limits the reading of one page of the pool list and the repair
// of one pool. All of them together have no limit: there can be any number.
var restoreStep = time.Minute

// restorePools looks at every pool that is not in restored, and adds the ones
// that need nothing more. An answer that leaves a pool out, or that could, is a
// failure: that pool can still need its requirement back.
func (e *localEmulator) restorePools(ctx context.Context, restored map[string]bool) error {
	var failures error
	pools := reservedPools{e}
	seen := map[string]bool{}
	for token := ""; ; {
		var page struct {
			UserPools []struct{ Id string }
			NextToken string
		}
		input := map[string]any{"MaxResults": 60}
		if token != "" {
			input["NextToken"] = token
		}
		limited, cancel := context.WithTimeout(ctx, restoreStep)
		err := pools.Pool(limited, "ListUserPools", input, &page)
		cancel()
		if err != nil {
			return errors.Join(failures, err)
		}
		if page.UserPools == nil {
			return errors.Join(failures, errors.New("the AWS Emulator did not list its user pools"))
		}
		for _, listed := range page.UserPools {
			if listed.Id == "" {
				failures = errors.Join(failures, errors.New("the AWS Emulator did not name a user pool"))
				continue
			}
			if restored[listed.Id] {
				continue
			}
			// One pool that cannot be repaired leaves no other one waiting.
			limited, cancel := context.WithTimeout(ctx, restoreStep)
			err := cognitoidp.RestoreMFA(limited, pools, listed.Id)
			cancel()
			restored[listed.Id] = err == nil
			failures = errors.Join(failures, err)
		}
		if token = page.NextToken; token == "" {
			return failures
		}
		if seen[token] {
			return errors.Join(failures, errors.New("the AWS Emulator repeated a part of its list of user pools"))
		}
		seen[token] = true
	}
}

// metadataAuthorities reads the operator's CA files for each use. A local
// identity provider creates its own authority when it starts, which can be
// after the simulator. A file that does not exist yet is skipped.
func metadataAuthorities(files func() []string) func() (*x509.CertPool, error) {
	return func() (*x509.CertPool, error) {
		pool := x509.NewCertPool()
		found := false
		for _, name := range files() {
			data, err := readAuthority(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			found = pool.AppendCertsFromPEM(data) || found
		}
		if !found {
			return nil, errors.New("no authority for the identity provider's metadata")
		}
		return pool, nil
	}
}

const authorityLimit = 64 << 10

// readAuthority reads a whole file or nothing. A sign-in waits for it, so a pipe
// without a writer must not hold it up.
func readAuthority(name string) ([]byte, error) {
	file, err := os.OpenFile(name, os.O_RDONLY|openWithoutWaiting, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("an authority must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, authorityLimit+1))
	if err == nil && len(data) > authorityLimit {
		err = fmt.Errorf("an authority file must have at most %d bytes", authorityLimit)
	}
	return data, err
}
