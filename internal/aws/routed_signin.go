package aws

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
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
	importRole   = "tenka-cognito-import"
	importTrust  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"cognito-idp.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	importPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:DescribeLogStreams","logs:PutLogEvents"],"Resource":"arn:aws:logs:*:*:log-group:/aws/cognito/*"}]}`
)

func (p emulatorPools) Import(ctx context.Context, pool string, file []byte) (accepted bool, err error) {
	role, err := p.importRole(ctx)
	if err != nil {
		return false, err
	}
	type job struct {
		JobId, PreSignedUrl, Status              string
		ImportedUsers, SkippedUsers, FailedUsers int
	}
	var answer struct{ UserImportJob job }
	if err := p.Pool(ctx, "CreateUserImportJob", map[string]string{"UserPoolId": pool, "JobName": "tenka-first-sign-in", "CloudWatchLogsRoleArn": role}, &answer); err != nil {
		return false, err
	}
	named := map[string]string{"UserPoolId": pool, "JobId": answer.UserImportJob.JobId}
	if err := p.upload(ctx, answer.UserImportJob.PreSignedUrl, file); err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			// Nobody would wait for the user of a job that goes on.
			stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = p.Pool(stop, "StopUserImportJob", named, nil)
		}
	}()
	if err := p.Pool(ctx, "StartUserImportJob", named, nil); err != nil {
		return false, err
	}
	for {
		if err := p.Pool(ctx, "DescribeUserImportJob", named, &answer); err != nil {
			return false, err
		}
		switch done := answer.UserImportJob; {
		case done.SkippedUsers != 0:
			return false, cognitoidp.OwnerFailure{Code: "UsernameExistsException", Message: "the user pool already has this user"}
		case done.Status != "Pending" && done.Status != "InProgress":
			return done.ImportedUsers == 1, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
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

func (p emulatorPools) importRole(ctx context.Context) (string, error) {
	create := iamForm("CreateRole", "RoleName", importRole, "AssumeRolePolicyDocument", importTrust, "Description", "Lets Tenka's SAML sign-in import users")
	_, status, err := p.emulator.query(ctx, browserRegion, "iam", create)
	if err == nil && status != http.StatusOK && status != http.StatusConflict {
		err = fmt.Errorf("the AWS Emulator did not create the role %s (HTTP %d)", importRole, status)
	}
	if err != nil {
		return "", err
	}
	var written struct{}
	if err := p.emulator.iam(ctx, browserRegion, iamForm("PutRolePolicy", "RoleName", importRole, "PolicyName", "log", "PolicyDocument", importPolicy), &written); err != nil {
		return "", err
	}
	var role struct {
		ARN string `xml:"GetRoleResult>Role>Arn"`
	}
	err = p.emulator.iam(ctx, browserRegion, iamForm("GetRole", "RoleName", importRole), &role)
	return role.ARN, err
}

func (p emulatorPools) Reserve() func() {
	p.emulator.pools.Lock()
	return p.emulator.pools.Unlock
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

// serveSigningCertificate answers with the certificate that verifies Tenka's
// SAML requests. The AWS Emulator would return one whose key signs nothing.
func (r *ServiceRoutes) serveSigningCertificate(ctx context.Context, w http.ResponseWriter, target string, body []byte) bool {
	if r.signIn == nil || target != routeTargets["cognito-idp"]+"GetSigningCertificate" {
		return false
	}
	var input struct{ UserPoolId string }
	err := json.Unmarshal(body, &input)
	if err == nil {
		err = emulatorPools{r.emulator}.Pool(ctx, "DescribeUserPool", map[string]string{"UserPoolId": input.UserPoolId}, nil)
	}
	if err != nil {
		return false // The AWS Emulator reports the invalid input or pool.
	}
	w.Header().Set("X-Simulator-AWS-Backend", "tenka")
	w.Header().Set("Content-Type", cognitoMedia)
	_ = json.NewEncoder(w).Encode(map[string]string{"Certificate": r.signIn.SigningCertificate()})
	return true
}

// restoreMFA repairs a pool that an earlier process left while a sign-in had
// lifted its MFA requirement. A sign-in in progress keeps the lock and
// repairs its own pool.
func (e *localEmulator) restoreMFA(ctx context.Context, pool map[string]any) error {
	tags, _ := pool["UserPoolTags"].(map[string]any)
	if tags[cognitoidp.PoolMFATag] == nil || !e.pools.TryLock() {
		return nil
	}
	defer e.pools.Unlock()
	id, _ := pool["Id"].(string)
	arn, _ := pool["Arn"].(string)
	return cognitoidp.RestoreMFA(ctx, emulatorPools{e}, id, arn)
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

func readAuthority(name string) ([]byte, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("an authority must be a regular file")
	}
	return io.ReadAll(io.LimitReader(file, 64<<10))
}
