package aws

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

// emulatorPools lets Tenka's SAML sign-in use the user pools of the AWS
// Emulator, which keeps the users, the clients and the tokens.
type emulatorPools struct{ emulator *localEmulator }

func (p emulatorPools) Pool(ctx context.Context, operation string, input, output any) error {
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

func (p emulatorPools) SignIn(ctx context.Context, domain string, query, form url.Values) (*url.URL, error) {
	page := url.URL{Scheme: "https", Host: p.emulator.host, Path: "/" + domain + "/login", RawQuery: query.Encode()}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, page.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := p.emulator.transport.RoundTrip(request)
	if err != nil {
		return nil, errors.New("the AWS Emulator is unavailable")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, routeObjectLimit))
	if response.StatusCode != http.StatusFound {
		return nil, fmt.Errorf("the AWS Emulator's sign-in page answered with status %d", response.StatusCode)
	}
	return url.Parse(response.Header.Get("Location"))
}

const importPause = 200 * time.Millisecond

// importRole lets an import write its log, which it cannot run without.
const (
	importRole    = "tenka-cognito-import"
	importPurpose = "Lets Tenka's SAML sign-in import users"
	importRights  = "log"
	importTrust   = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"cognito-idp.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	importPolicy  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:DescribeLogStreams","logs:PutLogEvents"],"Resource":"arn:aws:logs:*:*:log-group:/aws/cognito/*"}]}`
)

type importJob struct {
	JobId, PreSignedUrl, Status              string
	ImportedUsers, SkippedUsers, FailedUsers int
}

func (p emulatorPools) Import(ctx context.Context, pool string, file []byte) (accepted bool, err error) {
	role, err := p.importRole(ctx)
	if err != nil {
		return false, err
	}
	var answer struct{ UserImportJob importJob }
	if err := p.Pool(ctx, "CreateUserImportJob", map[string]string{"UserPoolId": pool, "JobName": "tenka-first-sign-in", "CloudWatchLogsRoleArn": role}, &answer); err != nil {
		return false, err
	}
	named := map[string]string{"UserPoolId": pool, "JobId": answer.UserImportJob.JobId}
	if err := p.upload(ctx, answer.UserImportJob.PreSignedUrl, file); err != nil {
		return false, err
	}
	err = p.Pool(ctx, "StartUserImportJob", named, nil)
	var refused cognitoidp.OwnerFailure
	if errors.As(err, &refused) && refused.Code != "InternalErrorException" {
		return false, err // The job never ran.
	}
	var done importJob
	if err == nil {
		done, err = p.awaitImport(ctx, named)
	}
	if err != nil {
		// Nobody would wait for the user of a job that goes on.
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		stopped := p.Pool(stop, "StopUserImportJob", named, nil)
		if _, unresolved := p.awaitImport(stop, named); unresolved != nil {
			err = errors.Join(err, stopped, fmt.Errorf("the import job still runs: %w", unresolved))
		}
		return false, cognitoidp.UncertainImport{Err: err}
	}
	switch ended := done.Status == "Succeeded" || done.Status == "Failed"; {
	case done.ImportedUsers == 0 && done.SkippedUsers != 0:
		return false, cognitoidp.OwnerFailure{Code: "UsernameExistsException", Message: "the user pool already has this user"}
	case ended && done.ImportedUsers == 0:
		return false, nil
	case done.Status == "Succeeded" && done.ImportedUsers == 1 && done.SkippedUsers == 0 && done.FailedUsers == 0:
		return true, nil
	}
	return false, cognitoidp.UncertainImport{Err: fmt.Errorf("the import job ended as %s with %d users", done.Status, done.ImportedUsers)}
}

// awaitImport returns a job that has ended.
func (p emulatorPools) awaitImport(ctx context.Context, named map[string]string) (importJob, error) {
	for {
		var answer struct{ UserImportJob importJob }
		if err := p.Pool(ctx, "DescribeUserImportJob", named, &answer); err != nil {
			return importJob{}, err
		}
		switch answer.UserImportJob.Status {
		case "Succeeded", "Failed", "Stopped", "Expired":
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

// importRole returns the role that Tenka creates. A role with this name that
// already exists is used only if it has exactly the trust and the rights that
// Tenka gives it. It is changed only if Tenka has created it and stopped before
// it wrote the rights: then it has Tenka's description and no rights at all.
func (p emulatorPools) importRole(ctx context.Context) (string, error) {
	create := iamForm("CreateRole", "RoleName", importRole, "AssumeRolePolicyDocument", importTrust, "Description", importPurpose)
	data, status, err := p.emulator.query(ctx, browserRegion, "iam", create)
	if err != nil {
		return "", err
	}
	var failure struct {
		Code string `xml:"Error>Code"`
	}
	exists := status != http.StatusOK && xml.Unmarshal(data, &failure) == nil && failure.Code == "EntityAlreadyExists"
	if status != http.StatusOK && !exists {
		return "", fmt.Errorf("the AWS Emulator did not create the role %s (HTTP %d)", importRole, status)
	}
	var role struct {
		ARN      string    `xml:"GetRoleResult>Role>Arn"`
		Trust    string    `xml:"GetRoleResult>Role>AssumeRolePolicyDocument"`
		Purpose  string    `xml:"GetRoleResult>Role>Description"`
		Boundary *struct{} `xml:"GetRoleResult>Role>PermissionsBoundary"`
	}
	ask := func(operation string, answer any, pairs ...string) error {
		return p.emulator.iam(ctx, browserRegion, iamForm(operation, append([]string{"RoleName", importRole}, pairs...)...), answer)
	}
	if err := ask("GetRole", &role); err != nil {
		return "", err
	}
	if exists {
		foreign := cognitoidp.Conflict("The role " + importRole + " is not as Tenka creates it, so Tenka does not use or change it. The first sign-in to a user pool with a PreSignUp trigger needs a role with this name. Find out who uses the present one.")
		var inline struct {
			Result *struct {
				Names []string `xml:"PolicyNames>member"`
				More  bool     `xml:"IsTruncated"`
			} `xml:"ListRolePoliciesResult"`
		}
		var attached struct {
			Result *struct {
				Policies []struct{} `xml:"AttachedPolicies>member"`
				More     bool       `xml:"IsTruncated"`
			} `xml:"ListAttachedRolePoliciesResult"`
		}
		if err := errors.Join(ask("ListRolePolicies", &inline), ask("ListAttachedRolePolicies", &attached)); err != nil {
			return "", err
		}
		if inline.Result == nil || attached.Result == nil {
			return "", fmt.Errorf("the AWS Emulator did not list the policies of the role %s", importRole)
		}
		trust, err := url.PathUnescape(role.Trust)
		if err != nil || !sameJSON(trust, importTrust) || role.Boundary != nil || len(attached.Result.Policies) != 0 || attached.Result.More || inline.Result.More {
			return "", foreign
		}
		switch names := inline.Result.Names; {
		case len(names) == 1 && names[0] == importRights:
			var policy struct {
				Document string `xml:"GetRolePolicyResult>PolicyDocument"`
			}
			if err := ask("GetRolePolicy", &policy, "PolicyName", importRights); err != nil {
				return "", err
			}
			if document, err := url.PathUnescape(policy.Document); err != nil || !sameJSON(document, importPolicy) {
				return "", foreign
			}
			return role.ARN, nil
		case len(names) != 0 || role.Purpose != importPurpose:
			return "", foreign
		}
	}
	var written struct{}
	return role.ARN, ask("PutRolePolicy", &written, "PolicyName", importRights, "PolicyDocument", importPolicy)
}

func (p emulatorPools) Reserve(ctx context.Context) (func(), error) {
	return p.emulator.pools.write(ctx)
}

// ConfigureFederation names the CA files for providers' metadata addresses.
func (r *ServiceRoutes) ConfigureFederation(authorities []string) error {
	if len(authorities) == 0 {
		return nil
	}
	if !r.FederationEnabled() {
		return errors.New("--aws-saml-metadata-ca requires a policy that lets tenka expose cognito.federation")
	}
	r.metadataCAs = authorities
	return nil
}

// OpenFederatedSignIn creates Tenka's SAML service provider for origin.
func (r *ServiceRoutes) OpenFederatedSignIn(origin string) (http.Handler, error) {
	if !r.FederationEnabled() {
		return nil, errors.New("the delegation leaves the federated sign-in to the AWS Emulator")
	}
	signIn, err := cognitoidp.NewFederatedSignIn(emulatorPools{r.emulator}, origin, metadataAuthorities(r.metadataCAs))
	if err != nil {
		return nil, err
	}
	r.signIn, r.signInOrigin = signIn, origin
	return signIn, nil
}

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
		cognitoidp.Retry(ctx, r.emulator.restorePools)
	})
	return nil
}

func (e *localEmulator) restorePools(ctx context.Context) error {
	var failures error
	owner := emulatorPools{e}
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
		if err := owner.Pool(ctx, "ListUserPools", input, &page); err != nil {
			return errors.Join(failures, err)
		}
		for _, listed := range page.UserPools {
			// One pool that cannot be repaired leaves no other one waiting.
			failures = errors.Join(failures, restorePool(ctx, owner, listed.Id))
		}
		if token = page.NextToken; token == "" || seen[token] {
			return failures
		}
		seen[token] = true
	}
}

func restorePool(ctx context.Context, owner emulatorPools, id string) error {
	var described struct {
		UserPool struct {
			Arn          string
			UserPoolTags map[string]string
		}
	}
	err := owner.Pool(ctx, "DescribeUserPool", map[string]string{"UserPoolId": id}, &described)
	var failure cognitoidp.OwnerFailure
	if errors.As(err, &failure) && failure.Code == "ResourceNotFoundException" {
		return nil // Somebody has deleted the pool.
	}
	if err != nil || described.UserPool.UserPoolTags[cognitoidp.PoolMFATag] != cognitoidp.PoolMFAMark {
		return err
	}
	return cognitoidp.RestoreMFA(ctx, owner, id, described.UserPool.Arn)
}

// metadataAuthorities reads the operator's CA files for each use. A local
// identity provider creates its own authority when it starts, which can be
// after the simulator. A file that does not exist yet is skipped.
func metadataAuthorities(files []string) func() (*x509.CertPool, error) {
	return func() (*x509.CertPool, error) {
		pool := x509.NewCertPool()
		found := false
		for _, name := range files {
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
