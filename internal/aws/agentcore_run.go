package aws

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// agentCoreServicePrincipal is the service that the Developer Guide lets
// assume the execution role of an agent runtime.
const agentCoreServicePrincipal = "bedrock-agentcore.amazonaws.com"

// agentCoreAdapter is the trusted module that takes the place of the server
// part of the bedrock_agentcore package inside the sandbox.
//
//go:embed agentcore_adapter.py
var agentCoreAdapter []byte

// AgentCoreRunner lets Amazon Bedrock AgentCore run agent code in the
// interpreter of the native Lambda functions. gateway is read per request.
func AgentCoreRunner(gateway func() *Gateway) *catalog.AgentCoreRunner {
	return &catalog.AgentCoreRunner{
		Role: func(ctx context.Context, tx *sql.Tx, role string) error {
			_, err := agentCoreRole(ctx, tx, role)
			return err
		},
		Code:   agentCoreCode,
		Bundle: agentCoreBundle,
		Ready: func(ctx context.Context) error {
			_, err := gateway().Lambdas.runner(ctx)
			return err
		},
		Run: func(ctx context.Context, run catalog.AgentCoreRun) (catalog.AgentCoreAnswer, error) {
			return gateway().runAgentCore(ctx, run)
		},
	}
}

func agentCoreRole(ctx context.Context, tx *sql.Tx, role string) (func(action, resource string) bool, error) {
	return serviceRoleDecision(ctx, tx, role, agentCoreServicePrincipal,
		&catalog.AgentCoreRefusal{Message: "The execution role does not exist in this account or does not trust " + agentCoreServicePrincipal + " without a condition."})
}

// agentCoreCode reads the code package of an agent runtime from the native S3
// store with the permissions of its execution role. The size is checked before
// the bytes are read. A refusal is a *catalog.AgentCoreRefusal.
func agentCoreCode(ctx context.Context, tx *sql.Tx, req catalog.AgentCoreCode) ([]byte, error) {
	allows, err := agentCoreRole(ctx, tx, req.Role)
	if err != nil {
		return nil, err
	}
	action := "s3:GetObject"
	if req.Version != "" {
		action = "s3:GetObjectVersion"
	}
	if !allows(action, "arn:aws:s3:::"+req.Bucket+"/"+req.Key) {
		return nil, &catalog.AgentCoreRefusal{Message: "The execution role does not allow " + action + " on the code package."}
	}
	q := &s3RequestTx{Tx: tx, context: ctx}
	missing := &catalog.AgentCoreRefusal{Message: "The code package does not exist in an Amazon S3 bucket of this Region."}
	if err := codePipelineBucket(q, req.Region, req.Bucket); errors.Is(err, catalog.ErrCodePipelineBucketMissing) {
		return nil, missing
	} else if err != nil {
		return nil, err
	}
	if err := s3Import(q, req.Bucket, req.Key); err != nil {
		return nil, err
	}
	var sequence, size int64
	var marker bool
	err = q.QueryRow("SELECT seq,marker,length(data) FROM aws_s3_versions WHERE bucket=? AND key=? AND (?='' OR version=?) ORDER BY seq DESC LIMIT 1",
		req.Bucket, req.Key, req.Version, req.Version).Scan(&sequence, &marker, &size)
	if errors.Is(err, sql.ErrNoRows) || err == nil && marker {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	if size > pythonruntime.MaxCodeBytes {
		return nil, &catalog.AgentCoreRefusal{Message: "The code package is larger than 256 KiB, the simulator's limit for guest code."}
	}
	var data []byte
	err = q.QueryRow("SELECT data FROM aws_s3_versions WHERE seq=?", sequence).Scan(&data)
	return data, err
}

func agentCoreBundle(code []byte, entry string) ([]byte, error) {
	bundle, err := pythonruntime.WithModule(code, "_tcsim_agentcore.py", agentCoreAdapter, "_tcsim_agentcore.handle")
	if err != nil {
		return nil, &catalog.AgentCoreRefusal{Message: "The code package is not a ZIP the sandbox takes: at most 256 KiB, 63 entries and 1 MiB unzipped with the simulator's module, holding only Python sources, requirements.txt and *.dist-info metadata."}
	}
	z, err := pythonruntime.ValidateCode(bundle, "_tcsim_agentcore.handle")
	if err != nil {
		return nil, err
	}
	for _, file := range z.File {
		if file.Name == entry {
			return bundle, nil
		}
	}
	return nil, &catalog.AgentCoreRefusal{Message: "The code package does not hold the file that entryPoint names."}
}

// runAgentCore runs one request in a new interpreter. The agent reaches AWS
// only through the SDK bridge of the native Lambda functions, as the execution
// role; what it prints is dropped.
func (g *Gateway) runAgentCore(ctx context.Context, run catalog.AgentCoreRun) (catalog.AgentCoreAnswer, error) {
	var answer catalog.AgentCoreAnswer
	guest, cancel := elbGuestContext(ctx)
	defer cancel()
	runner, err := g.Lambdas.runner(guest)
	if err != nil {
		return answer, err
	}
	in := g.savedInvocation(LambdaFunction{Region: run.Region, Role: run.Role, Code: run.Bundle, Handler: "_tcsim_agentcore.handle", Environment: run.Environment}, run.Payload, run.Timeout)
	in.Context = map[string]string{"entry_point": run.Entry, "session_id": run.Session, "request_id": run.Request}
	started := time.Now()
	result, err := runner.Run(guest, in)
	if err != nil {
		if time.Since(started) >= run.Timeout {
			return answer, &catalog.AgentCoreRefusal{Message: "The agent did not answer within the simulator's 30 seconds, the wait for a sandbox included, or before the session reached its maximum lifetime."}
		}
		return answer, &catalog.AgentCoreRefusal{Message: "The sandbox stopped the agent: it ended the interpreter, ran out of its 128 MiB of memory or wrote more than 256 KiB."}
	}
	if result.FunctionError || json.Unmarshal(result.Payload, &answer) != nil {
		return answer, &catalog.AgentCoreRefusal{Message: "The agent damaged the interpreter that ran it."}
	}
	return answer, nil
}
