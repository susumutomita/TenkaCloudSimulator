package aws

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

//go:embed bridge/*.py bridge/botocore/*.py bridge/http/*.py
var lambdaBridgeFiles embed.FS

func lambdaSDKFiles() fs.FS { sub, _ := fs.Sub(lambdaBridgeFiles, "bridge"); return sub }
func bridgeFailure(code, message string, status int) json.RawMessage {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": code, "message": message, "status": status}})
	return body
}

// bridgeResult is one line. It keeps <, > and & as they are: six bytes for each
// would count against the bound of an exchange.
func bridgeResult(result any) json.RawMessage {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(map[string]any{"result": result})
	return bytes.TrimSuffix(body.Bytes(), []byte{'\n'})
}

// capabilityBytes bounds an answer for a function. With its envelope it has to
// stay below the 64 KiB of one exchange.
const capabilityBytes = 48 << 10

type capabilityResponse struct {
	header   http.Header
	code     int
	body     bytes.Buffer
	exceeded bool
	limit    int // of the body in bytes, capabilityBytes by default
}

func (w *capabilityResponse) Header() http.Header { return w.header }
func (w *capabilityResponse) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *capabilityResponse) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	if len(p) > cmp.Or(w.limit, capabilityBytes)-w.body.Len() {
		w.exceeded = true
		return 0, http.ErrContentLength
	}
	return w.body.Write(p)
}

// executionRoleContext keeps the invocation's deadline and cancellation but
// drops every caller request value. A caller's session policy, identity or
// console/terminal boundary must never stand in for the saved execution role.
type executionRoleContext struct{ context.Context }

func (executionRoleContext) Value(any) any { return nil }

// A custom resource can own only the S3 mutations of its own invocation.
// Capture the host's request outside the guest frame and scope it to the SDK
// branch. A function behind a nested API Gateway request gets its own exchange.
func (g *Gateway) stackFunctionExchange(f LambdaFunction, request cfncallback.Request) pythonruntime.Exchange {
	return g.lambdaHTTP(f.Name != "", g.lambdaSDKWithStack(f, f.Region, &request))
}

type stackS3RequestKey struct{}

func stackS3Request(ctx context.Context) (cfncallback.Request, bool) {
	request, ok := ctx.Value(stackS3RequestKey{}).(cfncallback.Request)
	return request, ok
}

func lambdaSDKContext(ctx context.Context, service, operation string, stack *cfncallback.Request) context.Context {
	role := executionRoleContext{ctx}
	if stack != nil && service == "s3" && (operation == "PutObject" || operation == "DeleteObject" || operation == "DeleteObjects") {
		return context.WithValue(role, stackS3RequestKey{}, *stack)
	}
	return role
}

func (g *Gateway) lambdaSDKExchange(f LambdaFunction, region string) pythonruntime.Exchange {
	return g.lambdaSDKWithStack(f, region, nil)
}

// No socket or HTTP client is used here. Each call traverses the native gateway
// using only the saved function role and invocation region. Guest transport,
// credentials, identity headers and arbitrary destinations are never accepted.
func (g *Gateway) lambdaSDKWithStack(f LambdaFunction, region string, stack *cfncallback.Request) pythonruntime.Exchange {
	principal := strings.TrimPrefix(f.Role, "arn:aws:iam::000000000000:role/")
	return func(ctx context.Context, body json.RawMessage) (json.RawMessage, error) {
		if !localRole.MatchString(f.Role) || principal == core.Administrator || f.Region != region {
			return bridgeFailure("AccessDeniedException", "Invalid saved execution-role or region context.", 403), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var request struct {
			Service, Operation, Region string
			Parameters                 json.RawMessage
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || json.Unmarshal(body, &request) != nil {
			return bridgeFailure("InvalidRequest", "Use a local capability request object.", 400), nil
		}
		for field := range fields {
			if field != "service" && field != "operation" && field != "parameters" && field != "region" {
				return bridgeFailure("InvalidRequest", "Transport and identity overrides are unsupported.", 400), nil
			}
		}
		if request.Region != "" && request.Region != region {
			return bridgeFailure("InvalidRequest", "The local SDK is bound to the function region.", 400), nil
		}
		var parameters map[string]json.RawMessage
		if json.Unmarshal(request.Parameters, &parameters) != nil || parameters == nil {
			return bridgeFailure("InvalidRequest", "Parameters must be an object.", 400), nil
		}
		if g.Identities == nil || request.Service == "ssm" && g.Parameters == nil || request.Service == "s3" && (g.S3 == nil || g.Store == nil) {
			return bridgeFailure("ServiceException", "Local capability state is unavailable.", 500), nil
		}
		method, path, data := "POST", "/", []byte(request.Parameters)
		headers := http.Header{"X-Simulator-Principal": {principal}, "X-Simulator-Region": {region}}
		if request.Service == "s3" && (request.Operation == "ListObjectsV2" || request.Operation == "DeleteObjects") {
			for _, value := range parameters {
				if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
					return bridgeFailure("InvalidRequest", "null is not a value of a parameter.", 400), nil
				}
			}
			return g.lambdaS3Bucket(lambdaSDKContext(ctx, "s3", request.Operation, stack), headers, request.Operation, request.Parameters), nil
		}
		if request.Service == "ssm" && (request.Operation == "GetParameter" || request.Operation == "GetParameters") {
			headers.Set("Content-Type", "application/x-amz-json-1.1")
			headers.Set("X-Amz-Target", "AmazonSSM."+request.Operation)
		} else if request.Service == "s3" && (request.Operation == "GetObject" || request.Operation == "PutObject" || request.Operation == "DeleteObject") {
			var input struct{ Bucket, Key, Body, ContentType, VersionId string }
			if json.Unmarshal(request.Parameters, &input) != nil || !ValidBucket(input.Bucket) || input.Key == "" {
				return bridgeFailure("InvalidRequest", "Use a valid bucket and object key.", 400), nil
			}
			for field, raw := range parameters {
				allowed := field == "Bucket" || field == "Key" || field == "VersionId" && request.Operation != "PutObject" || (field == "Body" || field == "ContentType") && request.Operation == "PutObject"
				var scalar string
				if !allowed || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &scalar) != nil {
					return bridgeFailure("InvalidRequest", "Unsupported or non-string local object parameter.", 400), nil
				}
			}
			object := url.URL{Scheme: "http", Host: "simulator.invalid", Path: "/" + input.Bucket + "/" + input.Key}
			if _, supplied := parameters["VersionId"]; supplied {
				object.RawQuery = url.Values{"versionId": {input.VersionId}}.Encode()
			}
			path = object.RequestURI()
			data = nil
			switch request.Operation {
			case "GetObject":
				method = "GET"
			case "DeleteObject":
				method = "DELETE"
			case "PutObject":
				var err error
				data, err = base64.StdEncoding.DecodeString(input.Body)
				if _, ok := parameters["Body"]; !ok || err != nil || len(data) > 32<<10 {
					return bridgeFailure("InvalidRequest", "Object Body must be base64 data of at most 32 KiB.", 400), nil
				}
				method = "PUT"
				if input.ContentType != "" {
					headers.Set("Content-Type", input.ContentType)
				}
			}
		} else {
			return bridgeFailure("NotImplementedException", "Only declared SSM/S3 execution-role operations are supported.", 501), nil
		}
		scope := lambdaSDKContext(ctx, request.Service, request.Operation, stack)
		r, err := http.NewRequestWithContext(scope, method, "http://simulator.invalid"+path, bytes.NewReader(data))
		if err != nil {
			return bridgeFailure("InvalidRequest", "Invalid local request path.", 400), nil
		}
		r.Header = headers
		w := &capabilityResponse{header: make(http.Header)}
		if request.Service == "ssm" {
			g.serveSSM(w, r)
		} else {
			g.serveS3(w, r)
		}
		if w.exceeded {
			return bridgeFailure("EntityTooLarge", "Local SDK native responses support at most 48 KiB before capability encoding.", 400), nil
		}
		if w.code >= 300 {
			if request.Service == "s3" {
				return s3BridgeFailure(w), nil
			}
			code, message := "ServiceException", "Local service operation failed."
			var e struct {
				Type    string `json:"__type"`
				Message string `json:"message"`
			}
			if json.Unmarshal(w.body.Bytes(), &e) == nil && e.Type != "" {
				code, message = e.Type, e.Message
			}
			return bridgeFailure(code, message, w.code), nil
		}
		if request.Service == "ssm" {
			var result map[string]any
			if json.Unmarshal(w.body.Bytes(), &result) != nil {
				return bridgeFailure("ServiceException", "Invalid local service response.", 500), nil
			}
			result["ResponseMetadata"] = map[string]int{"HTTPStatusCode": w.code}
			return bridgeResult(result), nil
		}
		result := map[string]any{"ResponseMetadata": map[string]int{"HTTPStatusCode": w.code}}
		for _, pair := range [][2]string{{"ETag", "ETag"}, {"x-amz-version-id", "VersionId"}} {
			if v := w.Header().Get(pair[0]); v != "" {
				result[pair[1]] = v
			}
		}
		if v := w.Header().Get("x-amz-delete-marker"); v != "" {
			result["DeleteMarker"] = v == "true"
		}
		if request.Operation == "GetObject" {
			if w.body.Len() > 32<<10 {
				return bridgeFailure("EntityTooLarge", "Local SDK object bodies support at most 32 KiB.", 400), nil
			}
			result["Body"] = base64.StdEncoding.EncodeToString(w.body.Bytes())
			result["ContentLength"] = w.body.Len()
			result["ContentType"] = w.Header().Get("Content-Type")
			if length, err := strconv.Atoi(w.Header().Get("Content-Length")); err == nil {
				result["ContentLength"] = length
			}
		}
		return bridgeResult(result), nil
	}
}
