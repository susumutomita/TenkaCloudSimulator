package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Work that Tenka does for a principal of the AWS Emulator, such as a build or
// an API call of a function, uses that principal's role. The AWS Emulator
// issues its credentials and evaluates its policies.

// roleSession holds temporary credentials of an AWS Emulator role.
type roleSession struct {
	signer
	expires time.Time
}

// assume starts a session of a role whose trust policy admits the operator.
// The grant is remembered, so that the session can also use this simulator.
func (r *ServiceRoutes) assume(ctx context.Context, region, role, name string, lifetime time.Duration) (roleSession, error) {
	if r == nil || r.emulator == nil || !emulatorRoleARN.MatchString(role) {
		return roleSession{}, errors.New("invalid role session request")
	}
	data, status, err := r.emulator.query(ctx, region, "sts", url.Values{
		"Action": {"AssumeRole"}, "Version": {routeVersions["sts"]}, "RoleArn": {role}, "RoleSessionName": {name},
		"DurationSeconds": {strconv.Itoa(int(lifetime.Seconds()))},
	})
	if err != nil {
		return roleSession{}, err
	}
	var answer struct {
		Key     string    `xml:"AssumeRoleResult>Credentials>AccessKeyId"`
		Secret  string    `xml:"AssumeRoleResult>Credentials>SecretAccessKey"`
		Token   string    `xml:"AssumeRoleResult>Credentials>SessionToken"`
		Expires time.Time `xml:"AssumeRoleResult>Credentials>Expiration"`
	}
	if status != http.StatusOK {
		return roleSession{}, errors.New("the AWS Emulator refused a session of " + role)
	}
	if xml.Unmarshal(data, &answer) != nil || answer.Key == "" || answer.Secret == "" || answer.Token == "" ||
		r.roles != nil && !r.roles.remember(nil, data, false, time.Now()) {
		return roleSession{}, errors.New("the AWS Emulator returned invalid credentials")
	}
	return roleSession{signer{answer.Key, answer.Secret, answer.Token}, answer.Expires}, nil
}
