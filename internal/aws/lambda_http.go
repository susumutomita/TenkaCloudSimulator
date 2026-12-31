package aws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/guesthttp"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// lambdaHTTPRequests bounds the HTTP requests of one invocation.
const lambdaHTTPRequests = 32

// lambdaExchange gives one invocation of a saved function its SDK and HTTP
// capabilities.
func (g *Gateway) lambdaExchange(f LambdaFunction, region string) pythonruntime.Exchange {
	// An SDK-only provider, such as an agent runtime, has no function name.
	return g.lambdaHTTP(f.Name != "", g.lambdaSDKExchange(f, region))
}

// lambdaHTTP answers the HTTP requests of a function without any network. The
// only destination is an API Gateway stage of this simulator, by the URL that
// AWS gives it. The request takes the path of a client of that stage: WAF, the
// resource policy of its function and that function's own role decide. Nothing
// of the caller of the function, and no simulator credential, goes with it.
// Without allowed every destination is refused.
func (g *Gateway) lambdaHTTP(allowed bool, sdk pythonruntime.Exchange) pythonruntime.Exchange {
	requests := 0
	return func(ctx context.Context, message json.RawMessage) (json.RawMessage, error) {
		call, ok, err := guesthttp.Read(message)
		if !ok {
			return sdk(ctx, message)
		}
		if err != nil {
			return guesthttp.Fail(guesthttp.Failed, "The local HTTP capability takes one valid HTTP/1.1 request at a time."), nil
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		region, api := apiEndpoint(call.Host)
		if api == "" || !allowed || g.APIGateway == nil {
			return guesthttp.Fail(guesthttp.Refused, "A local function reaches only the https execute-api URLs of this simulator."), nil
		}
		// No 403 for an unknown API: a grader would take it for a decision of WAF.
		if _, err = g.APIGateway.API(ctx, region, api); serviceMissing(err) {
			return guesthttp.Fail(guesthttp.Refused, "This simulator has no such REST API."), nil
		} else if err != nil {
			return nil, err
		}
		if call.Request == nil {
			return guesthttp.Connected(), nil
		}
		if requests++; requests > lambdaHTTPRequests {
			return guesthttp.Fail(guesthttp.Refused, "One local invocation may send at most 32 HTTP requests."), nil
		}
		stage, rest, _ := strings.Cut(strings.TrimPrefix(call.Request.URL.Path, "/"), "/")
		w := &capabilityResponse{header: http.Header{}, limit: guesthttp.MaxBytes}
		err = g.serveRESTRoute(w, call.Request.WithContext(executionRoleContext{ctx}), restTarget{region: region, api: api, stage: stage, path: "/" + rest, guest: true, answer: call.Timeout}, call.Body)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, pythonruntime.ErrAnswer):
			return guesthttp.Fail(guesthttp.Timeout, "The read operation timed out"), nil
		case err != nil:
			apiError(w, err)
		}
		if w.exceeded {
			return guesthttp.Fail(guesthttp.Failed, "An HTTP response to a local function may have at most 40 KiB."), nil
		}
		return call.Answer(w.code, w.header, w.body.Bytes()), nil
	}
}

// apiEndpoint splits {api}.execute-api.{region}.amazonaws.com.
func apiEndpoint(host string) (region, api string) {
	parts := strings.Split(host, ".")
	if len(parts) != 5 || parts[1] != "execute-api" || parts[3] != "amazonaws" || parts[4] != "com" || !slices.Contains(Regions, parts[2]) || !apiLocalID.MatchString(parts[0]) {
		return "", ""
	}
	return parts[2], parts[0]
}

// restTarget is one request to a deployed stage.
type restTarget struct {
	region, api, stage, path string
	// guest marks a request of a running function. Its answer keeps the headers
	// that a browser on the console origin must not get, and the function behind
	// the stage runs beside the one that waits, without HTTP of its own.
	guest  bool
	answer time.Duration
	client netip.Addr // for the web ACL of the stage
}
