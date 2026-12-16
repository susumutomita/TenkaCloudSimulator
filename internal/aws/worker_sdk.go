package aws

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// BuildActions is an operator ceiling. Project IAM is checked separately on every call.
type BuildActions map[string]bool

type workerFrame struct {
	region, service, target string
	payload                 []byte
}

func decodeWorkerFrame(input []byte, binary bool) (workerFrame, error) {
	region, rest, _ := bytes.Cut(input, []byte{'\n'})
	service, rest, _ := bytes.Cut(rest, []byte{'\n'})
	target, payload, ok := bytes.Cut(rest, []byte{'\n'})
	if !ok || len(region) == 0 || len(region) > 32 || len(service) == 0 || len(service) > 64 || len(target) == 0 || len(target) > 129 || binary != workerOperations[string(target)].binary {
		return workerFrame{}, errors.New("invalid SDK frame")
	}
	return workerFrame{string(region), string(service), string(target), payload}, nil
}

type workerCall func(workerFrame) (int, []byte)

type workerSDK struct {
	routes               *ServiceRoutes
	parameters, projects http.Handler
}

type workerRequest struct {
	catalog.BuildIdentity
	policy         core.Policy
	action, target string
	data           []byte
}

type workerOperation struct {
	action           string
	external, binary bool
	dispatch         func(workerSDK, context.Context, workerRequest) (int, []byte)
}

// Only registered, bounded adapters can run. HeadObject shares the GetObject
// permission. Neither project data nor an SDK request can add an operation.
var workerOperations = map[string]workerOperation{
	"S3.GetObject":                      {action: "s3:GetObject", external: true, binary: true, dispatch: workerSDK.object},
	"S3.HeadObject":                     {action: "s3:GetObject", external: true, binary: true, dispatch: workerSDK.object},
	"S3.PutObject":                      {action: "s3:PutObject", external: true, binary: true, dispatch: workerSDK.object},
	"DynamoDB_20120810.GetItem":         {action: "dynamodb:GetItem", external: true, dispatch: workerSDK.item},
	"DynamoDB_20120810.PutItem":         {action: "dynamodb:PutItem", external: true, dispatch: workerSDK.item},
	"AmazonSSM.GetParameter":            {action: "ssm:GetParameter", dispatch: workerSDK.parameter},
	"CodeBuild_20161006.StartBuild":     {action: "codebuild:StartBuild", dispatch: workerSDK.childBuild},
	"CodeBuild_20161006.BatchGetBuilds": {action: "codebuild:BatchGetBuilds", dispatch: workerSDK.childBuild},
}

func (actions BuildActions) Allow(action string) error {
	if actions[action] {
		return fmt.Errorf("duplicate CodeBuild action %q", action)
	}
	for _, op := range workerOperations {
		if op.action == action {
			actions[action] = true
			return nil
		}
	}
	return fmt.Errorf("unsupported CodeBuild action %q", action)
}

func (routes *ServiceRoutes) CheckBuildActions(actions BuildActions, child bool) error {
	if child != actions["codebuild:StartBuild"] {
		return errors.New("child worker and codebuild:StartBuild must be enabled together")
	}
	for _, op := range workerOperations {
		if !actions[op.action] {
			continue
		}
		service, _, _ := strings.Cut(op.action, ":")
		if !routes.enabled(service) || routes.external[service] != op.external || (op.external && routes.emulator == nil) {
			return fmt.Errorf("no compatible route for %s", op.action)
		}
	}
	return nil
}

// ConfigureBuilds binds the catalog ports for the selected owners. The
// catalog has no knowledge of the SDK wire format or the enabled actions.
func (routes *ServiceRoutes) ConfigureBuilds(cfg *catalog.Config, worker *BuildWorker, logs *CloudWatchLogsStore) {
	cfg.CodeBuildSource = routes.CodeBuildSource()
	cfg.BuildProject = routes.BuildProjectReader()
	cfg.CodeBuildLogs = routes.CodeBuildLogs(logs)
	if worker != nil {
		cfg.BuildRunner = worker.Runner()
		cfg.BuildHistoryEnv = worker.HistoryEnv
		if worker.Actions["codebuild:StartBuild"] || worker.Actions["codebuild:BatchGetBuilds"] {
			cfg.Authorize = BuildAuthorizer(cfg.Authorize)
		}
	}
}

// Use the already configured handlers, without constructing a second gateway.
func (g *Gateway) BindBuildWorker(worker *BuildWorker, routes *ServiceRoutes) {
	if worker == nil {
		return
	}
	worker.sdk = workerSDK{routes: routes, projects: g.Catalog}
	if g.Parameters != nil {
		worker.sdk.parameters = http.HandlerFunc(g.serveSSM)
	}
}

func denyWorkerCall() (int, []byte) {
	return 403, []byte(`{"__type":"AccessDeniedException","message":"Local build operation denied."}`)
}

func (sdk workerSDK) bind(ctx context.Context, grants BuildActions, session catalog.BuildSession) workerCall {
	if len(grants) == 0 || session == nil || sdk.routes == nil {
		return nil
	}
	return func(frame workerFrame) (int, []byte) {
		op := workerOperations[frame.target]
		sig, signed := ctx.Value(routedSignatureKey{}).(sdkSignature)
		owner, _, _ := strings.Cut(op.action, ":")
		if op.dispatch == nil || owner != frame.service || !grants[op.action] || !signed || sig.key != "TCSIMOPERATOR" || sig.service != "codebuild" || sig.region != frame.region {
			return denyWorkerCall()
		}
		request := workerRequest{target: frame.target, action: op.action, data: frame.payload}
		// Fetch fresh authority while the build is still active. Do not hold
		// a database transaction across the operation, including child builds.
		check, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		err := session(check, func(tx *sql.Tx, who catalog.BuildIdentity) error {
			if who.Region != sig.region {
				return errors.New("invalid build region")
			}
			policy, err := sdk.routes.codeBuildRolePolicy(check, tx, who.Region, who.Role)
			if err != nil || policy == nil {
				return errors.New("build role unavailable")
			}
			request.BuildIdentity, request.policy = who, *policy
			return nil
		})
		cancel()
		if err != nil {
			return denyWorkerCall()
		}
		timeout := 1500 * time.Millisecond
		if op.action == "codebuild:StartBuild" {
			timeout = 12 * time.Second
		}
		call, done := context.WithTimeout(ctx, timeout)
		defer done()
		return op.dispatch(sdk, call, request)
	}
}
