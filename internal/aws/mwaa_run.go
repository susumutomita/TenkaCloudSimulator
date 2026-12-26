package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// mwaaPrincipals are the services that the user guide lets assume the execution
// role of an environment. It asks for both.
var mwaaPrincipals = []string{"airflow.amazonaws.com", "airflow-env.amazonaws.com"}

const (
	// mwaaDagFiles leaves one entry of the sandbox's ZIP for mwaaAirflow.
	mwaaDagFiles = 63
	mwaaHandler  = "_tcsim_airflow.handle"
)

// mwaaAirflow is the trusted module that takes the place of Apache Airflow
// inside the sandbox.
//
//go:embed mwaa_airflow.py
var mwaaAirflow []byte

// MWAARunner lets Amazon MWAA read a DAG folder and run its Python in the
// interpreter of the native Lambda functions. gateway is read per request.
func MWAARunner(gateway func() *Gateway) *catalog.MWAARunner {
	return &catalog.MWAARunner{
		Folder: mwaaFolder,
		Trust: func(ctx context.Context, tx *sql.Tx, role catalog.MWAARole) error {
			_, err := mwaaTrusted(ctx, tx, role)
			return err
		},
		Ready: func(ctx context.Context) error {
			_, err := gateway().Lambdas.runner(ctx)
			return err
		},
		Run: func(ctx context.Context, run catalog.MWAARun) (catalog.MWAAOutput, error) {
			return gateway().runMWAA(ctx, run)
		},
	}
}

// mwaaTrusted returns what the execution role allows, or a *catalog.MWAARefusal
// when Amazon MWAA cannot assume it.
func mwaaTrusted(ctx context.Context, tx *sql.Tx, role catalog.MWAARole) (allows func(action, resource string) bool, err error) {
	for _, service := range mwaaPrincipals {
		if allows, err = serviceRoleDecision(ctx, tx, role.ARN(), service, &catalog.MWAARefusal{Message: "The execution role does not exist in this account or does not trust " + service + " without a condition."}); err != nil {
			return nil, err
		}
	}
	return allows, nil
}

// mwaaFolder reads the Python files of a DAG folder with what the execution
// role allows. It returns no files when the folder still has the state known.
// A refusal is a *catalog.MWAARefusal.
func mwaaFolder(ctx context.Context, tx *sql.Tx, from catalog.MWAAFolder, known string) (catalog.MWAAFiles, error) {
	var none catalog.MWAAFiles
	refuse := func(format string, args ...any) (catalog.MWAAFiles, error) {
		return none, &catalog.MWAARefusal{Message: fmt.Sprintf(format, args...)}
	}
	allows, err := mwaaTrusted(ctx, tx, from.Role)
	if err != nil {
		return none, err
	}
	if err := codePipelineBucket(&s3RequestTx{Tx: tx, context: ctx}, from.Region, from.Bucket); errors.Is(err, catalog.ErrCodePipelineBucketMissing) {
		return refuse("The bucket %s does not exist in %s.", from.Bucket, from.Region)
	} else if err != nil {
		return none, err
	}
	bucket := "arn:aws:s3:::" + from.Bucket
	if !allows("s3:ListBucket", bucket) {
		return refuse("The execution role does not allow s3:ListBucket on %s.", bucket)
	}
	prefix := strings.Trim(from.Path, "/") + "/"
	rows, err := tx.QueryContext(ctx, `SELECT key, etag, modified, length(data) FROM objects
		WHERE bucket=?1 AND substr(key,1,length(?2))=?2 AND substr(key,-3)='.py' ORDER BY key LIMIT ?3`, from.Bucket, prefix, mwaaDagFiles+1)
	if err != nil {
		return none, err
	}
	defer rows.Close()
	var names []string
	state, total := sha256.New(), 0
	for rows.Next() {
		var key, etag, modified string
		var size int
		if err := rows.Scan(&key, &etag, &modified, &size); err != nil {
			return none, err
		}
		names, total = append(names, strings.TrimPrefix(key, prefix)), total+size
		_, _ = fmt.Fprintf(state, "%q %q %q %d\n", key, etag, modified, size)
	}
	if err := rows.Close(); err != nil {
		return none, err
	}
	if len(names) > mwaaDagFiles || total > pythonruntime.MaxExpandedBytes-len(mwaaAirflow) {
		return refuse("The DAG folder has more than %d Python files or %d KiB of them, the simulator's limits.", mwaaDagFiles, (pythonruntime.MaxExpandedBytes-len(mwaaAirflow))>>10)
	}
	for _, name := range names {
		if !allows("s3:GetObject", bucket+"/"+prefix+name) {
			return refuse("The execution role does not allow s3:GetObject on %s/%s%s.", bucket, prefix, name)
		}
	}
	files := catalog.MWAAFiles{State: hex.EncodeToString(state.Sum(nil))}
	if files.State == known {
		return files, nil
	}
	var code bytes.Buffer
	z := zip.NewWriter(&code)
	for _, name := range names {
		data, err := core.ReadObjectSnapshot(ctx, tx, from.Region, from.Bucket, prefix+name, pythonruntime.MaxExpandedBytes)
		if err != nil {
			return none, err
		}
		// Airflow reads only the files that contain both words as DAG files.
		if text := bytes.ToLower(data); bytes.Contains(text, []byte("dag")) && bytes.Contains(text, []byte("airflow")) {
			files.Dags = append(files.Dags, name)
		}
		entry, err := z.Create(name)
		if err != nil {
			return none, err
		}
		if _, err := entry.Write(data); err != nil {
			return none, err
		}
	}
	if err := z.Close(); err != nil {
		return none, err
	}
	if files.Code, err = pythonruntime.WithModule(code.Bytes(), "_tcsim_airflow.py", mwaaAirflow, mwaaHandler); err != nil {
		return refuse("The Python files of the DAG folder need names that are safe, unique paths, and at most %d KiB when they are compressed, the simulator's limit.", pythonruntime.MaxCodeBytes>>10)
	}
	return files, nil
}

// runMWAA gives one event to the module above in a new interpreter. The DAG
// code reaches AWS only through the SDK bridge of the native Lambda functions,
// as the execution role.
func (g *Gateway) runMWAA(ctx context.Context, run catalog.MWAARun) (catalog.MWAAOutput, error) {
	var output catalog.MWAAOutput
	guest, cancel := elbGuestContext(ctx)
	defer cancel()
	runner, err := g.Lambdas.runner(guest)
	if err != nil {
		return output, err
	}
	in := g.savedInvocation(LambdaFunction{Region: run.Region, Role: run.Role.ARN(), Code: run.Code, Handler: mwaaHandler}, run.Event, catalog.MWAARunLimit)
	in.Context, in.Background, in.Begin, in.Answer = nil, true, run.Begin, run.Answer
	result, err := runner.Run(guest, in)
	output.Payload, output.Logs = catalog.MWAAAnswer(result.Payload), result.LogEnd
	if err == nil && result.FunctionError {
		err = errors.New("the DAG code damaged the interpreter that ran it")
	}
	return output, err
}
