package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	instanceCredentialLife  = 6 * time.Hour
	instanceCredentialRenew = time.Hour // what is left when new ones are issued
	instanceAPIDeadline     = 60 * time.Second
	instanceService         = "ec2.amazonaws.com"
	instanceMetadataAddress = "169.254.169.254"
)

// InstanceAPI is what a virtual machine reaches at its metadata address beside
// the metadata: temporary credentials for the role of its instance profile, and
// the AWS API of this simulator. A simulator creates it before its identities,
// so it refuses until Admit.
type InstanceAPI struct {
	access atomic.Pointer[instanceAccess]
}

type instanceAccess struct {
	authority *STSAuthority
	api       http.Handler
}

// Admit names who issues the credentials, and the handler that authenticates
// each request with them. The handler must accept nothing but such a signature.
func (a *InstanceAPI) Admit(authority *STSAuthority, api http.Handler) {
	if a != nil {
		a.access.Store(&instanceAccess{authority, api})
	}
}

// ErrInstanceCaller refuses what a virtual machine sends without a role session.
var ErrInstanceCaller = fmt.Errorf("%w: a virtual machine signs with a role session", errLocalKey)

// instanceS3Host is an S3 endpoint that a guest can name, with its bucket.
// https://docs.aws.amazon.com/general/latest/gr/s3.html
var instanceS3Host = regexp.MustCompile(`^(?:([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.)?s3(?:-fips)?(?:\.dualstack)?(?:[.-][a-z0-9-]+)?\.amazonaws\.com$`)

type instanceRequestKey struct{}

// fromInstance reports a request that arrived on the private network of one
// virtual machine. Its proxy ended the TLS of the client inside that machine.
func fromInstance(ctx context.Context) bool {
	_, ok := ctx.Value(instanceRequestKey{}).(string)
	return ok
}

// serve passes a request to an AWS endpoint name, or a signed one to the metadata
// address itself, to the API, and reports whether r is one. Names of other
// networks stay unknown to the guest.
func (a *InstanceAPI) serve(w http.ResponseWriter, r *http.Request, instance string) bool {
	host := strings.ToLower(r.Host)
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	// A client that has the metadata address as its endpoint URL needs no proxy.
	direct := host == instanceMetadataAddress && strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !direct && !strings.HasSuffix(host, ".amazonaws.com") {
		return false
	}
	var access *instanceAccess
	if a != nil {
		access = a.access.Load()
	}
	if access == nil {
		http.Error(w, "the AWS API is not ready", http.StatusServiceUnavailable)
		return true
	}
	// The limits of the metadata service are for its own short answers.
	deadline := time.Now().Add(instanceAPIDeadline)
	control := http.NewResponseController(w)
	_, _ = control.SetReadDeadline(deadline), control.SetWriteDeadline(deadline)
	ctx := context.WithValue(r.Context(), instanceRequestKey{}, instance)
	if parts := instanceS3Host.FindStringSubmatch(host); parts != nil && parts[1] != "" {
		ctx = context.WithValue(ctx, s3HostBucketKey{}, parts[1])
	} else if parts == nil && !direct && RefuseSignedS3(w, r, errS3Unrouted) {
		return true // An access point, for example: its path would be read as a bucket.
	}
	access.api.ServeHTTP(w, r.WithContext(ctx))
	return true
}

// MetadataRole issues the credentials that a machine finds at its metadata address.
// A path that it does not have gives errNoInstanceRole.
type MetadataRole interface {
	answer(ctx context.Context, path string) (string, error)
}

// instanceRole issues the credentials of one virtual machine.
type instanceRole struct {
	api   *InstanceAPI
	db    *sql.DB
	owner EC2GuestOwner

	mu     sync.Mutex
	roleID string
	issued STSCredentials
	since  time.Time
}

var errNoInstanceRole = errors.New("the instance has no role")

// read returns the instance profile, and the role in it now.
func (i *instanceRole) read(ctx context.Context) (profile IAMInstanceProfile, role IAMRole, err error) {
	if i == nil || i.owner.ProfileName == "" {
		return profile, role, errNoInstanceRole
	}
	tx, err := i.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return profile, role, err
	}
	defer func() { _ = tx.Rollback() }()
	profile, err = iamProfileRead(ctx, tx, i.owner.ProfileName, false)
	if missing := (ssmFailure{}); errors.As(err, &missing) || err == nil && (profile.InstanceProfileID != i.owner.ProfileID || len(profile.Roles) != 1) {
		return profile, role, errNoInstanceRole
	}
	if err != nil {
		return profile, role, err
	}
	return profile, profile.Roles[0], nil
}

// credentials returns those of role, the same ones until an hour before they end.
func (i *instanceRole) credentials(ctx context.Context, role IAMRole) (STSCredentials, time.Time, error) {
	var access *instanceAccess
	if i.api != nil {
		access = i.api.access.Load()
	}
	if access == nil {
		return STSCredentials{}, time.Time{}, errNoInstanceRole
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	now := access.authority.now()
	if i.roleID == role.RoleID && now.Before(i.issued.Expiration.Add(-instanceCredentialRenew)) {
		return i.issued, i.since, nil
	}
	gateway := &Gateway{Roles: &IAMRoleStore{db: i.db}}
	issued, err := access.authority.IssueContext(ctx, STSSessionRequest{
		Principal: role.RoleName, RoleARN: role.Arn, RoleID: role.RoleID, SessionName: i.owner.Instance, Duration: instanceCredentialLife,
		Snapshot: func(ctx context.Context) (core.Policy, error) { return gateway.stsSessionPolicy(ctx, role) },
		Validate: func(ctx context.Context) error {
			current, err := gateway.stsRole(ctx, role.Arn)
			if err == nil && current.RoleID != role.RoleID {
				err = errRoleReplaced
			}
			return err
		}})
	if err != nil {
		return STSCredentials{}, time.Time{}, err
	}
	i.roleID, i.issued, i.since = role.RoleID, issued, now
	return issued, now, nil
}

const instanceCredentialPath = "/latest/meta-data/iam/security-credentials"

// answer returns the metadata of the instance profile at path. A path that the
// metadata does not have, and an instance without a role, give errNoInstanceRole.
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instance-metadata-security-credentials.html
func (i *instanceRole) answer(ctx context.Context, path string) (string, error) {
	name, listed := strings.CutPrefix(path, instanceCredentialPath)
	if !listed && path != "/latest/meta-data/iam/info" {
		return "", errNoInstanceRole
	}
	profile, role, err := i.read(ctx)
	if err != nil {
		return "", err
	}
	const stamp = "2006-01-02T15:04:05Z"
	if !listed {
		return instanceJSON(struct{ Code, LastUpdated, InstanceProfileArn, InstanceProfileId string }{"Success", time.Now().UTC().Format(stamp), profile.Arn, profile.InstanceProfileID})
	}
	if name == "" || name == "/" {
		return role.RoleName, nil
	}
	if name != "/"+role.RoleName {
		return "", errNoInstanceRole
	}
	trusted, err := iamTrustForService(role.AssumeRolePolicyDocument, instanceService)
	if err != nil {
		return "", err
	}
	if !trusted {
		return instanceJSON(struct{ Code, Message, LastUpdated string }{"AssumeRoleUnauthorizedAccess", "EC2 cannot assume the role " + role.RoleName + ".  Please see documentation at https://docs.aws.amazon.com/IAM/latest/UserGuide/troubleshoot_iam-ec2.html#troubleshoot_iam-ec2_errors-info-doc.", time.Now().UTC().Format(stamp)})
	}
	issued, since, err := i.credentials(ctx, role)
	if err != nil {
		return "", err
	}
	return issued.metadata(since)
}

// metadata is the answer of the metadata service for the credentials.
func (c STSCredentials) metadata(since time.Time) (string, error) {
	const stamp = "2006-01-02T15:04:05Z"
	return instanceJSON(struct{ Code, LastUpdated, Type, AccessKeyId, SecretAccessKey, Token, Expiration string }{
		"Success", since.UTC().Format(stamp), "AWS-HMAC", c.AccessKeyID, c.SecretAccessKey, c.SessionToken, c.Expiration.UTC().Format(stamp)})
}

func instanceJSON(value any) (string, error) {
	text, err := json.MarshalIndent(value, "", "  ")
	return string(text), err
}
