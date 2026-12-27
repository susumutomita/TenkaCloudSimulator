package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const buildProjectGroup = "codebuild.projects"

var buildProjectRoutes = routeGroup{
	service: "codebuild",
	operations: map[string]bool{
		"CreateProject": true, "UpdateProject": true, "DeleteProject": true, "BatchGetProjects": true, "ListProjects": true,
	},
	validate: func(r *ServiceRoutes) error {
		if !r.external["iam"] {
			return errors.New("delegated CodeBuild projects require delegated IAM")
		}
		return nil
	},
}

var errProjectOwner = errors.New("local CodeBuild project owner unavailable")

// Delegation requires the verified local operator of CodeBuild, or of a pipeline
// that starts a build, in the same Region, regardless of where the project and
// its role are stored. A pipeline that its source started has no request.
func signedBuildOperator(ctx context.Context, region string) bool {
	if catalog.PipelineRegion(ctx) == region {
		return true
	}
	sig, ok := ctx.Value(routedSignatureKey{}).(sdkSignature)
	return ok && sig.key == "TCSIMOPERATOR" && (sig.service == "codebuild" || sig.service == "codepipeline") && sig.region == region
}

// Only signed, local operator requests can ask the selected owner for project
// configuration or IAM documents. No request headers or credentials flow from
// a build or its caller to the other process.
func (routes *ServiceRoutes) buildLookup(ctx context.Context, region, target string, query url.Values, body []byte) ([]byte, error) {
	if !signedBuildOperator(ctx, region) ||
		routes == nil || !routes.external[buildProjectGroup] || routes.emulator == nil {
		return nil, errProjectOwner
	}
	service, media, operation := "codebuild", "application/x-amz-json-1.1", routeTargets["codebuild"]+target
	if query != nil {
		service, media, operation = "iam", "application/x-www-form-urlencoded", ""
		query.Set("Action", target)
		query.Set("Version", routeVersions["iam"])
		body = []byte(query.Encode())
	}
	resp, err := routes.emulator.invoke(ctx, region, service, "POST", "/", media, operation, body)
	if err != nil {
		return nil, errProjectOwner
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return nil, errProjectOwner
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(out) > limit {
		return nil, errProjectOwner
	}
	return out, nil
}

func (routes *ServiceRoutes) buildProjectReader() catalog.BuildProjectReader {
	if routes == nil || !routes.external[buildProjectGroup] {
		return nil
	}
	return func(ctx context.Context, region, name string) (map[string]any, error) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		body, _ := json.Marshal(map[string][]string{"names": {name}})
		data, err := routes.buildLookup(ctx, region, "BatchGetProjects", nil, body)
		if err != nil {
			return nil, err
		}
		var result struct {
			Projects         []map[string]any
			ProjectsNotFound []string
		}
		if !stsUniqueJSON(data) || json.Unmarshal(data, &result) != nil {
			return nil, errProjectOwner
		}
		if len(result.Projects) == 0 && len(result.ProjectsNotFound) == 1 && result.ProjectsNotFound[0] == name {
			return nil, sql.ErrNoRows
		}
		if len(result.Projects) != 1 || len(result.ProjectsNotFound) != 0 {
			return nil, errProjectOwner
		}
		return result.Projects[0], nil
	}
}
