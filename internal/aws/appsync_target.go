package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// appSyncServicePrincipal is the service that the Developer Guide lets assume
// the role of a data source.
const appSyncServicePrincipal = "appsync.amazonaws.com"

// AppSyncLambda lets direct Lambda resolvers of AWS AppSync run the native
// Lambda functions. gateway is read per request.
func AppSyncLambda(gateway func() *Gateway) *catalog.AppSyncLambda {
	return &catalog.AppSyncLambda{
		Ready: func(ctx context.Context) error {
			_, err := gateway().Lambdas.runner(ctx)
			return err
		},
		Invoke: func(ctx context.Context, call catalog.AppSyncCall) ([]byte, error) {
			return gateway().invokeAppSync(ctx, call)
		},
	}
}

// invokeAppSync runs the function with the permissions of the data source's
// service role: the role must trust AWS AppSync and allow lambda:InvokeFunction
// on the function. A caller learns that a function is missing only from a role
// that may invoke it.
func (g *Gateway) invokeAppSync(ctx context.Context, call catalog.AppSyncCall) ([]byte, error) {
	name, err := elbFunctionName(call.Region, call.Function)
	if err != nil {
		return nil, &catalog.AppSyncFailure{Type: "ValidationException", Message: "The data source must name the unqualified ARN of a Lambda function of this Region and account."}
	}
	if len(call.Event) > elbEventBytes {
		return nil, &catalog.AppSyncFailure{Type: "RequestTooLargeException", Message: "The resolver context exceeds the local 256 KiB Lambda event limit."}
	}
	denied := &catalog.AppSyncFailure{Type: "AccessDeniedException", Message: "The service role of the data source is missing, does not trust appsync.amazonaws.com or does not allow lambda:InvokeFunction on the function."}
	result, err := g.runLambda(ctx, call.Region, name, call.Event, 0, 0, func(tx *sql.Tx) error {
		allows, err := serviceRoleDecision(ctx, tx, call.Role, appSyncServicePrincipal, denied)
		if err == nil && !allows("lambda:InvokeFunction", lambdaARN(call.Region, name)) {
			err = denied
		}
		return err
	})
	var refused ssmFailure
	switch {
	case errors.Is(err, errLambdaMissing):
		return nil, &catalog.AppSyncFailure{Type: "ResourceNotFoundException", Message: "The Lambda function of the data source was not found."}
	case errors.As(err, &refused):
		return nil, &catalog.AppSyncFailure{Type: refused.code, Message: "The Lambda function cannot run: " + refused.message}
	case errors.Is(err, errLambdaStopped):
		return nil, &catalog.AppSyncFailure{Type: "Lambda:Unhandled", Message: "The Lambda function was stopped: time, memory, output or sandbox limit."}
	case err != nil:
		return nil, err
	}
	if !result.FunctionError {
		return result.Payload, nil
	}
	var raised struct{ ErrorType, ErrorMessage string }
	if json.Unmarshal(result.Payload, &raised) != nil || raised.ErrorType == "" {
		raised.ErrorType = "Lambda:Unhandled"
	}
	if raised.ErrorType == "UnauthorizedException" {
		raised.ErrorMessage = "You are not authorized to make this call."
	}
	return nil, &catalog.AppSyncFailure{Type: raised.ErrorType, Message: raised.ErrorMessage}
}
