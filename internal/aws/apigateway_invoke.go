package aws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// wafProxyEvent decodes only the trusted REST v1 fields needed for inspection.
// The provider-owned event builder still owns header and credential exclusion.
type wafProxyContext struct {
	APIID string `json:"apiId"`
	Stage string `json:"stage"`
}
type wafProxyEvent struct {
	Path            string          `json:"path"`
	HTTPMethod      string          `json:"httpMethod"`
	Body            string          `json:"body"`
	IsBase64Encoded bool            `json:"isBase64Encoded"`
	RequestContext  wafProxyContext `json:"requestContext"`
}

// invokeREST is private and not an HTTP entrypoint. The host must independently
// authenticate its local client before selecting trusted regional routing state.
// Function code, service permission and execution-role trust are captured in one
// SQLite read transaction so deletion/recreation cannot borrow a previous grant.
func (g *Gateway) invokeREST(ctx context.Context, region string, route RESTRoute, path, method string, event []byte) (apirouting.ProxyResponse, error) {
	return g.runREST(ctx, restTarget{region: region, path: path}, route, method, event)
}

func (g *Gateway) runREST(ctx context.Context, target restTarget, route RESTRoute, method string, event []byte) (apirouting.ProxyResponse, error) {
	region, path := target.region, target.path
	fail := func() (apirouting.ProxyResponse, error) {
		return apirouting.ProxyResponse{}, apiFailure("BadGatewayException", "The local Lambda proxy integration failed.")
	}
	if g.Lambdas == nil || route.Method.MethodIntegration == nil || !json.Valid(event) || len(event) > apirouting.MaxProxyEventBytes {
		return fail()
	}
	if g.WAF != nil {
		var proxy wafProxyEvent
		if json.Unmarshal(event, &proxy) != nil || proxy.IsBase64Encoded || proxy.Path != path || proxy.HTTPMethod != method || proxy.RequestContext.APIID != route.API.ID || proxy.RequestContext.Stage != route.Stage.StageName {
			return fail()
		}
		stageARN := "arn:aws:apigateway:" + region + "::/restapis/" + route.API.ID + "/stages/" + route.Stage.StageName
		decision, e := g.WAF.Evaluate(ctx, region, stageARN, path, []byte(proxy.Body))
		if e != nil {
			return fail()
		}
		if decision.Action == "BLOCK" {
			return apirouting.ProxyResponse{StatusCode: 403, Headers: map[string]string{"Content-Type": "application/json"}, Body: `{"message":"Forbidden"}`}, nil
		}
	}
	integration := route.Method.MethodIntegration
	prefix := "arn:aws:apigateway:" + region + ":lambda:path/2015-03-31/functions/" + "arn:aws:lambda:" + region + ":000000000000:function:"
	if integration.Type != "AWS_PROXY" || integration.HTTPMethod != "POST" || !strings.HasPrefix(integration.URI, prefix) || !strings.HasSuffix(integration.URI, "/invocations") {
		return fail()
	}
	name := strings.TrimSuffix(strings.TrimPrefix(integration.URI, prefix), "/invocations")
	if !lambdaName.MatchString(name) {
		return fail()
	}
	source := "arn:aws:execute-api:" + region + ":000000000000:" + route.API.ID + "/" + route.Stage.StageName + "/" + method + "/" + strings.TrimPrefix(path, "/")
	tx, err := g.Lambdas.db.BeginTx(ctx, nil)
	if err != nil {
		return fail()
	}
	defer tx.Rollback()
	var data string
	if err = tx.QueryRowContext(ctx, "SELECT document FROM aws_lambda_functions WHERE region=? AND name=?", region, name).Scan(&data); err != nil {
		return fail()
	}
	var function LambdaFunction
	if err = json.Unmarshal([]byte(data), &function); err != nil || function.Name != name || function.Region != region {
		return fail()
	}
	policy, _, err := lambdaPolicyRead(ctx, tx, region, name)
	if err != nil || !lambdaPolicyAllowsAPI(policy, region, name, source) {
		return fail()
	}
	if err = iamExecutionRole(ctx, tx, function.Role); err != nil {
		return fail()
	}
	if err = tx.Commit(); err != nil {
		return fail()
	}
	deadline, cancel := context.WithTimeout(ctx, 29*time.Second)
	defer cancel()
	runner, err := g.Lambdas.runner(deadline)
	if err != nil {
		return fail()
	}
	run := g.savedInvocation(function, event, time.Duration(function.Timeout)*time.Second)
	if target.guest {
		run.Exchange, run.Nested, run.Answer = g.lambdaHTTP(false, g.lambdaSDKExchange(function, region)), true, target.answer
	}
	result, err := runner.Run(deadline, run)
	if errors.Is(err, pythonruntime.ErrAnswer) {
		return apirouting.ProxyResponse{}, err
	}
	if err != nil || result.FunctionError {
		return fail()
	}
	response, err := apirouting.ParseProxyResponse(result.Payload)
	if err != nil {
		return fail()
	}
	return response, nil
}
