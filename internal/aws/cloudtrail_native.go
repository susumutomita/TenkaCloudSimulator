package aws

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// NativeAudit records a call of a natively served service in the CloudTrail
// event history. catalog.Engine.AuditNative implements it.
type NativeAudit func(w http.ResponseWriter, r *http.Request, principal string, call catalog.NativeCall) (http.ResponseWriter, func())

// cloudTrailSignedLookup admits the read of the event history, the one CloudTrail
// operation that SigV4 credentials of this simulator can sign. The handler still
// asks for cloudtrail:LookupEvents.
func cloudTrailSignedLookup(r *http.Request) bool {
	target := r.Header.Get("X-Amz-Target") // The SDKs for JavaScript and Go leave the namespace out.
	return r.Method == http.MethodPost && r.URL.Path == "/" && r.URL.RawPath == "" && r.URL.RawQuery == "" && !r.URL.ForceQuery &&
		len(r.Header.Values("X-Amz-Target")) == 1 && (target == lookupEvents || target == "CloudTrail_20131101.LookupEvents") &&
		len(r.Header.Values("Content-Type")) == 1 && r.Header.Get("Content-Type") == "application/x-amz-json-1.1"
}

func (g *Gateway) audit(w http.ResponseWriter, r *http.Request, call catalog.NativeCall) (http.ResponseWriter, func()) {
	if g.Audit == nil {
		return w, func() {}
	}
	// The handlers authorize this identity, so the event names it. For a session
	// it is the one that signed: the access boundary has put it here.
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = core.Administrator
	}
	return g.Audit(w, r, principal, call)
}

// audited adds a name to an event when the row that query selects exists, and
// takes the name from that row. Any other name is left out: a caller can put
// anything there, also a secret in the wrong field. A client that has gone away
// does not stop the query, because its request is recorded too.
func audited(r *http.Request, db *sql.DB, call *catalog.NativeCall, parameter, resource, query string, args ...any) {
	var name string
	if db == nil || db.QueryRowContext(context.WithoutCancel(r.Context()), query, args...).Scan(&name) != nil {
		return
	}
	call.Parameters[parameter] = name
	call.Resources = append(call.Resources, catalog.NativeResource{Type: resource, Name: name})
}

// auditLambdaCode describes UpdateFunctionCode. CloudTrail adds the API date to
// the event name and leaves the ZipFile parameter out.
// https://docs.aws.amazon.com/lambda/latest/dg/logging-using-cloudtrail.html
func (g *Gateway) auditLambdaCode(r *http.Request, region, function string) catalog.NativeCall {
	call := catalog.NativeCall{Source: "lambda.amazonaws.com", Name: "UpdateFunctionCode20150331v2", Region: region, Parameters: map[string]any{}}
	if g.Lambdas != nil {
		audited(r, g.Lambdas.db, &call, "functionName", "AWS::Lambda::Function",
			"SELECT name FROM aws_lambda_functions WHERE region=? AND name=?", region, function)
	}
	return call
}

// auditAccessKeyStatus describes UpdateAccessKey. IAM is a global service, whose
// events are logged in US East (N. Virginia).
func (g *Gateway) auditAccessKeyStatus(r *http.Request, in url.Values) catalog.NativeCall {
	call := catalog.NativeCall{Source: "iam.amazonaws.com", Name: "UpdateAccessKey", Region: "us-east-1", Parameters: map[string]any{}}
	audited(r, g.Roles.db, &call, "userName", "AWS::IAM::User", "SELECT name FROM aws_iam_users WHERE name=?", in.Get("UserName"))
	audited(r, g.Roles.db, &call, "accessKeyId", "AWS::IAM::AccessKey", "SELECT key_id FROM aws_iam_access_keys WHERE key_id=?", in.Get("AccessKeyId"))
	if status := in.Get("Status"); status == "Active" || status == "Inactive" {
		call.Parameters["status"] = status
	}
	return call
}

// auditParameter describes PutParameter. The value and the description are free
// text that the caller chose, so neither is recorded.
func (g *Gateway) auditParameter(r *http.Request, region string, input ssmRequest) catalog.NativeCall {
	call := catalog.NativeCall{Source: "ssm.amazonaws.com", Name: "PutParameter", Region: region, Parameters: map[string]any{}}
	audited(r, g.Parameters.db, &call, "name", cloudControlParameterType,
		"SELECT name FROM aws_ssm_parameters WHERE region=? AND name=?", region, input.Name)
	if input.Type == "String" || input.Type == "StringList" || input.Type == "SecureString" {
		call.Parameters["type"] = input.Type
	}
	if input.Overwrite {
		call.Parameters["overwrite"] = true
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
	call := catalog.NativeCall{Source: "s3.amazonaws.com", Name: name, Region: s3RequestRegion(r), Parameters: map[string]any{}}
	if g.S3 != nil {
		var region string
		if g.S3.db.QueryRowContext(context.WithoutCancel(r.Context()), "SELECT region FROM buckets WHERE name=?", bucket).Scan(&region) == nil {
			call.Region, call.Parameters["bucketName"] = region, bucket
			call.Resources = []catalog.NativeResource{{Type: "AWS::S3::Bucket", Name: bucket}}
		}
	}
	return call, true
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
