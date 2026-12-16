package aws

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// CodeBuildSource is opt-in. The project and its role must have the same
// owner. A delegated S3 read still requires trust and object authorization.
func (routes *ServiceRoutes) CodeBuildSource() catalog.BuildSourceReader {
	if !routes.enabled("codebuild") || routes.external["codebuild"] || routes.external["iam"] != routes.delegatedProjects {
		return nil
	}
	return routes.buildSource
}

func (routes *ServiceRoutes) codeBuildRolePolicy(ctx context.Context, tx *sql.Tx, region, role string) (*core.Policy, error) {
	const prefix = "arn:aws:iam::000000000000:role/"
	name := strings.TrimPrefix(role, prefix)
	if !iamRoleName.MatchString(name) {
		return nil, nil
	}
	if routes.delegatedProjects {
		return routes.delegatedBuildPolicy(ctx, region, name)
	}
	record, err := iamReadRole(ctx, tx, name, false)
	var missing ssmFailure
	if errors.As(err, &missing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	trust, err := iamTrustForService(record.AssumeRolePolicyDocument, "codebuild.amazonaws.com")
	if err != nil || !trust {
		return nil, nil
	}
	var document string
	err = tx.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", record.RoleName).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	policy, err := core.ParsePolicy([]byte(document))
	if err != nil {
		return nil, nil
	}
	return &policy, nil
}

func (routes *ServiceRoutes) buildSource(ctx context.Context, tx *sql.Tx, region, role, bucket, key string) ([]byte, bool, error) {
	if !validS3Key(key) {
		return nil, false, nil
	}
	policy, err := routes.codeBuildRolePolicy(ctx, tx, region, role)
	if err != nil {
		return nil, false, err
	}
	if policy == nil || core.Evaluate(*policy, "s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key) != "allowed" {
		return nil, false, nil
	}
	if !routes.external["s3"] {
		data, err := core.ReadObjectSnapshot(ctx, tx, region, bucket, key, catalog.MaxBuildSourceBytes)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return data, err == nil, err
	}
	auth, ok := ctx.Value(routedSignatureKey{}).(sdkSignature)
	if !ok || auth.key != "TCSIMOPERATOR" || auth.service != "codebuild" || auth.region != region {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := time.Now().UTC()
	date := now.Format("20060102")
	scope := sdkSignature{service: "s3", region: region, date: date, scope: date + "/" + region + "/s3/aws4_request", headers: "x-amz-date"}
	headers := make(http.Header)
	headers.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	resp, err := routes.emulator.send(ctx, scope, "GET", "/"+bucket+"/"+key, "", headers, nil)
	if err != nil {
		return nil, false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength > catalog.MaxBuildSourceBytes {
		return nil, false, nil
	}
	if location := resp.Header.Get("X-Amz-Bucket-Region"); location != "" && location != region {
		return nil, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, catalog.MaxBuildSourceBytes+1))
	if err != nil || len(data) > catalog.MaxBuildSourceBytes {
		return nil, false, nil
	}
	return data, true, nil
}
