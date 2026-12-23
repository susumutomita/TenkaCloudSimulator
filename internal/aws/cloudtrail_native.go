package aws

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// NativeAudit records a call of a natively served service in the CloudTrail
// event history. catalog.Engine.AuditNative implements it.
type NativeAudit func(w http.ResponseWriter, r *http.Request, principal string, call catalog.NativeCall) (http.ResponseWriter, func())

func (g *Gateway) audit(w http.ResponseWriter, r *http.Request, call catalog.NativeCall) (http.ResponseWriter, func()) {
	if g.Audit == nil {
		return w, func() {}
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if identity, ok := SDKIdentityFromContext(r.Context()); ok {
		principal = identity.Principal
	}
	if principal == "" {
		principal = core.Administrator
	}
	return g.Audit(w, r, principal, call)
}

// auditLambdaCode describes UpdateFunctionCode. CloudTrail adds the API date to
// the event name and leaves the ZipFile parameter out.
// https://docs.aws.amazon.com/lambda/latest/dg/logging-using-cloudtrail.html
func auditLambdaCode(region, function string) catalog.NativeCall {
	return catalog.NativeCall{Source: "lambda.amazonaws.com", Name: "UpdateFunctionCode20150331v2", Region: region,
		Parameters: map[string]any{"functionName": function},
		Resources:  []catalog.NativeResource{{Type: "AWS::Lambda::Function", Name: function}}}
}

// auditedAccessKeyID is narrower than what UpdateAccessKey accepts: a secret
// access key that was put into the ID field does not match it.
var auditedAccessKeyID = regexp.MustCompile(`^[A-Z0-9]{16,32}$`)

// auditAccessKeyStatus describes UpdateAccessKey. IAM is a global service, whose
// events are logged in US East (N. Virginia). A value that is not well formed
// is left out: it could be anything, also a secret in the wrong field.
func auditAccessKeyStatus(in url.Values, validUser bool) catalog.NativeCall {
	call := catalog.NativeCall{Source: "iam.amazonaws.com", Name: "UpdateAccessKey", Region: "us-east-1", Parameters: map[string]any{}}
	if user := in.Get("UserName"); validUser {
		call.Parameters["userName"] = user
		call.Resources = append(call.Resources, catalog.NativeResource{Type: "AWS::IAM::User", Name: user})
	}
	if id := in.Get("AccessKeyId"); auditedAccessKeyID.MatchString(id) {
		call.Parameters["accessKeyId"] = id
		call.Resources = append(call.Resources, catalog.NativeResource{Type: "AWS::IAM::AccessKey", Name: id})
	}
	if status := in.Get("Status"); status == "Active" || status == "Inactive" {
		call.Parameters["status"] = status
	}
	return call
}

// auditPublicAccess describes a change of the public access block of a bucket.
// CloudTrail names these calls differently from the API, and logs no object
// request in the event history.
// https://docs.aws.amazon.com/AmazonS3/latest/userguide/cloudtrail-logging-s3-info.html
func (g *Gateway) auditPublicAccess(r *http.Request, query url.Values) (catalog.NativeCall, bool) {
	name := map[string]string{http.MethodPut: "PutBucketPublicAccessBlock", http.MethodDelete: "DeleteBucketPublicAccessBlock"}[r.Method]
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if name == "" || key != "" || !query.Has("publicAccessBlock") || !ValidBucket(bucket) {
		return catalog.NativeCall{}, false
	}
	region := s3RequestRegion(r)
	if g.Store != nil {
		if found, err := g.Store.BucketContext(r.Context(), bucket); err == nil {
			region = found.Region
		}
	}
	return catalog.NativeCall{Source: "s3.amazonaws.com", Name: name, Region: region,
		Parameters: map[string]any{"bucketName": bucket},
		Resources:  []catalog.NativeResource{{Type: "AWS::S3::Bucket", Name: bucket}}}, true
}

// s3RequestRegion is the Region a request for an unknown bucket was sent to.
func s3RequestRegion(r *http.Request) string {
	region := r.Header.Get("X-Simulator-Region")
	if _, scope, ok := strings.Cut(r.Header.Get("Authorization"), "Credential="); ok {
		if parts := strings.Split(scope, "/"); len(parts) > 3 {
			region = parts[2]
		}
	}
	for _, known := range Regions {
		if region == known {
			return region
		}
	}
	return "us-east-1"
}
