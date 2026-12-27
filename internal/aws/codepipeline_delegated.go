package aws

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// CodePipelineS3 gives the actions of a pipeline the role and the objects of the
// stores that the routes select. An object in the AWS Emulator is written when
// its action runs, so it stays if the state of the execution cannot be stored.
func (routes *ServiceRoutes) CodePipelineS3() *catalog.CodePipelineObjects {
	bridge := *LocalCodePipelineS3
	if routes == nil || routes.emulator == nil {
		return &bridge
	}
	if routes.external["iam"] {
		bridge.Role = routes.pipelineRole
	}
	if routes.external["s3"] {
		bridge.Versioned = routes.pipelineVersioned
		bridge.Read = routes.pipelineRead
		bridge.Write = routes.pipelineWrite
	}
	return &bridge
}

// pipelineWait bounds one step of an action, which holds a transaction.
const pipelineWait = time.Minute

// pipelineRole lets the AWS Emulator decide what the role of a pipeline may do.
func (routes *ServiceRoutes) pipelineRole(ctx context.Context, _ *sql.Tx, role string) (func(action, resource string) string, error) {
	bounded, cancel := context.WithTimeout(ctx, pipelineWait)
	defer cancel()
	if routes.trusts(bounded, role, "codepipeline.amazonaws.com", catalog.PipelineARN(ctx)) != nil {
		return nil, catalog.ErrCodePipelineRole
	}
	return func(action, resource string) string {
		ctx, cancel := context.WithTimeout(ctx, pipelineWait)
		defer cancel()
		refused, err := routes.emulator.refusal(ctx, pipelineRegion(ctx, resource), rolePrincipal{arn: role, session: path.Base(role)}, action, resource)
		if err != nil || refused != "" {
			return "implicitDeny"
		}
		return "allowed"
	}, nil
}

// pipelineRegion is the Region of a resource, or of the request for an object.
func pipelineRegion(ctx context.Context, resource string) string {
	if parts := strings.SplitN(resource, ":", 5); len(parts) == 5 && parts[3] != "" {
		return parts[3]
	}
	if region := catalog.PipelineRegion(ctx); region != "" {
		return region
	}
	if sig, ok := ctx.Value(routedSignatureKey{}).(sdkSignature); ok {
		return sig.region
	}
	return "us-east-1"
}

// pipelineObject sends one S3 request as the operator. The policy of the role was
// evaluated before.
func (routes *ServiceRoutes) pipelineObject(ctx context.Context, region, method, target string, query url.Values, body []byte) (http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, pipelineWait)
	defer cancel()
	var header http.Header
	send := func(method string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error) {
		e := routes.emulator
		response, err := e.signedWith(ctx, signer{e.key, e.secret, ""}, region, "s3", method, target, query, headers, body)
		data, status, err := readEmulatorObject(response, err, catalog.MaxBuildObjectBytes)
		if err != nil {
			return nil, nil, 0, err
		}
		header = response.Header
		return header, data, status, nil
	}
	var data []byte
	var status int
	var err error
	if method == http.MethodPut {
		data, status, err = storeObject(send, http.Header{}, body)
	} else {
		_, data, status, err = send(method, query, http.Header{}, nil)
	}
	if err != nil {
		return nil, nil, err
	}
	if home := header.Get("X-Amz-Bucket-Region"); home != "" && home != region {
		return nil, nil, catalog.ErrCodePipelineBucketMissing
	}
	if status == http.StatusOK {
		return header, data, nil
	}
	var failure struct{ Code string }
	_ = xml.Unmarshal(data, &failure)
	switch failure.Code {
	case "NoSuchBucket":
		return nil, nil, catalog.ErrCodePipelineBucketMissing
	case "NoSuchKey":
		return nil, nil, catalog.ErrCodePipelineObjectMissing
	}
	return nil, nil, fmt.Errorf("the AWS Emulator refused an object of a pipeline: %d %s", status, failure.Code)
}

func (routes *ServiceRoutes) pipelineVersioned(ctx context.Context, _ *sql.Tx, region, bucket string) (bool, error) {
	_, data, err := routes.pipelineObject(ctx, region, http.MethodGet, "/"+bucket, url.Values{"versioning": {""}}, nil)
	if err != nil {
		return false, err
	}
	var versioning struct{ Status string }
	if err := xml.Unmarshal(data, &versioning); err != nil {
		return false, errors.New("the AWS Emulator returned no versioning state")
	}
	return versioning.Status == "Enabled", nil
}

func (routes *ServiceRoutes) pipelineRead(ctx context.Context, _ *sql.Tx, region, bucket, key string) (catalog.CodePipelineObject, error) {
	if dotSegment(key) {
		return catalog.CodePipelineObject{}, catalog.ErrCodePipelineObjectMissing
	}
	header, data, err := routes.pipelineObject(ctx, region, http.MethodGet, "/"+bucket+"/"+key, nil, nil)
	if err != nil {
		return catalog.CodePipelineObject{}, err
	}
	modified, err := http.ParseTime(header.Get("Last-Modified"))
	if err != nil {
		return catalog.CodePipelineObject{}, errors.New("the AWS Emulator returned an object without its date")
	}
	return catalog.CodePipelineObject{Data: data, VersionID: header.Get("X-Amz-Version-Id"), ETag: header.Get("ETag"), Modified: modified}, nil
}

func (routes *ServiceRoutes) pipelineWrite(ctx context.Context, _ *sql.Tx, region, bucket, key string, data []byte) error {
	if key == "" || len(key) > 1024 || !validText(key) || dotSegment(key) {
		return catalog.ErrCodePipelineKeyInvalid
	}
	_, _, err := routes.pipelineObject(ctx, region, http.MethodPut, "/"+bucket+"/"+key, nil, data)
	return err
}
