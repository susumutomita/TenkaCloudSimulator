package apirouting

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Specificity orders matches by literal, named, then greedy segment.
func Specificity(template string) string {
	candidate := ""
	for _, part := range SplitPath(template) {
		switch {
		case strings.HasSuffix(part, "+}"):
			candidate += "0"
		case strings.HasPrefix(part, "{"):
			candidate += "1"
		default:
			candidate += "2"
		}
	}
	return candidate
}

// BuildGatewayEvent starts with the same bounded, sanitized proxy event
// as the native REST service. Only verified claims may enter the authorizer.
// https://docs.aws.amazon.com/apigateway/latest/developerguide/http-api-develop-integrations-lambda.html
func BuildGatewayEvent(request *http.Request, route ProxyRequest, body []byte, version string, claims map[string]string) ([]byte, error) {
	raw, err := BuildProxyEvent(request, route, body)
	if err != nil || (version == "1.0" && claims == nil) {
		return raw, err
	}
	var wire map[string]any
	switch version {
	case "1.0":
		if err := json.Unmarshal(raw, &wire); err != nil {
			return nil, err
		}
		ctx, ok := wire["requestContext"].(map[string]any)
		if !ok {
			return nil, errors.New("missing REST context")
		}
		ctx["authorizer"] = map[string]any{"claims": claims}
	case "2.0":
		var data struct {
			MultiValueHeaders, MultiValueQueryStringParameters map[string][]string
			PathParameters                                     map[string]string
			RequestContext                                     struct{ AccountID string }
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, err
		}
		key := request.Method + " " + route.ResourcePath
		ctx := map[string]any{
			"requestId": route.RequestID, "accountId": data.RequestContext.AccountID, "apiId": route.APIID, "stage": route.Stage, "routeKey": key,
			"http": map[string]string{"method": request.Method, "path": route.Path, "sourceIp": "127.0.0.1", "protocol": request.Proto, "userAgent": request.UserAgent()},
		}
		if claims != nil {
			ctx["authorizer"] = map[string]any{"jwt": map[string]any{"claims": claims, "scopes": strings.Fields(claims["scope"])}}
		}
		wire = map[string]any{"version": "2.0", "routeKey": key, "rawPath": request.URL.EscapedPath(), "rawQueryString": request.URL.RawQuery,
			"headers": joined(data.MultiValueHeaders), "queryStringParameters": joined(data.MultiValueQueryStringParameters),
			"pathParameters": data.PathParameters, "body": string(body), "isBase64Encoded": false, "requestContext": ctx}
	default:
		return nil, errors.New("unsupported API payload format")
	}
	encoded, err := json.Marshal(wire)
	if len(encoded) > MaxProxyEventBytes {
		return nil, errEventBudget
	}
	return encoded, err
}

func joined(values map[string][]string) map[string]string {
	if values == nil {
		return nil
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = strings.Join(v, ",")
	}
	return out
}
