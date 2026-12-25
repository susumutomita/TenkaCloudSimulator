package aws

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	eksTokenPrefix = "k8s-aws-v1."
	eksTokenBytes  = 8 << 10
)

// eksTokenQuery are the parameters of the URL in a token, each exactly once.
// Only the session token of a role can be missing.
var eksTokenQuery = []string{"Action", "Version", "X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature"}

// AuthenticateKubernetes verifies the bearer token of a request to the
// Kubernetes API of a cluster. It is what `aws eks get-token` prints: a
// presigned URL of sts:GetCallerIdentity whose signature covers the name of the
// cluster. No request is sent to that URL; the simulator checks the signature
// itself, with the local credentials that STS issued. The token is good for
// nothing else, so the request gets no identity but the caller of that API.
// https://docs.aws.amazon.com/eks/latest/best-practices/identity-and-access-management.html
func (a *STSAuthority) AuthenticateKubernetes(r *http.Request) (*http.Request, SDKIdentity, error) {
	fail := fmt.Errorf("the request has no valid token for the cluster")
	region, cluster, _, ok := catalog.KubernetesCluster(r.URL.Path)
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "+eksTokenPrefix)
	if !ok || !bearer || len(r.Header.Values("Authorization")) != 1 || len(token) > eksTokenBytes {
		return nil, SDKIdentity{}, fail
	}
	signed, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
	if err != nil {
		return nil, SDKIdentity{}, fail
	}
	s, ok := eksTokenSignature(string(signed), r.Host)
	if !ok {
		return nil, SDKIdentity{}, fail
	}
	ctx, identity, err := a.authenticatePresigned(r.Context(), s, "host;x-k8s-aws-id", "host:"+s.Host+"\nx-k8s-aws-id:"+cluster+"\n")
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	caller := catalog.KubernetesCaller{Region: region, Cluster: cluster, Principal: identity.ARN}
	if role, assumed := strings.CutPrefix(identity.ARN, "arn:aws:sts::"+identity.Account+":assumed-role/"); assumed {
		// An access entry names the role, whose path is always / here.
		role, caller.Session, _ = strings.Cut(role, "/")
		caller.Principal = "arn:aws:iam::" + identity.Account + ":role/" + role
	}
	return r.Clone(catalog.WithKubernetesCaller(ctx, caller)), identity, nil
}

// eksTokenSignature reads the presigned URL of a token. here is the host of the
// request that brought it.
func eksTokenSignature(text, here string) (s PortSignature, ok bool) {
	target, err := url.Parse(text)
	if err != nil || target.Scheme != "https" && target.Scheme != "http" || target.User != nil || target.Path != "/" || target.Fragment != "" || !eksTokenHost(target, here) {
		return s, false
	}
	values, err := url.ParseQuery(target.RawQuery)
	if err != nil {
		return s, false
	}
	for name, given := range values {
		if len(given) != 1 || name != "X-Amz-Security-Token" && !slices.Contains(eksTokenQuery, name) {
			return s, false
		}
	}
	scope := strings.Split(values.Get("X-Amz-Credential"), "/")
	seconds, err := strconv.ParseUint(values.Get("X-Amz-Expires"), 10, 16)
	stamp := values.Get("X-Amz-Date")
	if err != nil || seconds == 0 || seconds > uint64(portSignatureLifetime.Seconds()) || values.Get("Action") != "GetCallerIdentity" || values.Get("Version") != "2011-06-15" ||
		values.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || values.Get("X-Amz-SignedHeaders") != "host;x-k8s-aws-id" ||
		len(scope) != 5 || len(stamp) < 8 || !slices.Equal(scope[1:], []string{stamp[:8], scope[2], "sts", "aws4_request"}) {
		return s, false
	}
	signature := values.Get("X-Amz-Signature")
	values.Del("X-Amz-Signature")
	// A token is valid for 15 minutes, whatever X-Amz-Expires says: the AWS CLI
	// signs for 60 seconds and lets clients keep the token for 14 minutes.
	return PortSignature{AccessKeyID: scope[0], SessionToken: values.Get("X-Amz-Security-Token"), Region: scope[2], Service: "sts", Time: stamp, Lifetime: portSignatureLifetime,
		Method: http.MethodGet, Path: "/", Query: strings.ReplaceAll(values.Encode(), "+", "%20"), Host: target.Host, Signature: signature}, true
}

// eksTokenHost accepts an STS endpoint of AWS, whose name is only signed here,
// and the endpoint of the simulator: a loopback name of it, or the one that the
// client uses for this request.
func eksTokenHost(target *url.URL, here string) bool {
	if ip := net.ParseIP(target.Hostname()); target.Host == here || target.Hostname() == "localhost" || ip != nil && ip.IsLoopback() {
		return true
	}
	return target.Host == "sts.amazonaws.com" || slices.ContainsFunc(Regions, func(region string) bool { return target.Host == "sts."+region+".amazonaws.com" })
}
