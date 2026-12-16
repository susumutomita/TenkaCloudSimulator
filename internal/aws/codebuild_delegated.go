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

var errProjectOwner = errors.New("local CodeBuild project owner unavailable")

// Only signed, local operator requests can ask the selected owner for project
// configuration or IAM documents. No request headers or credentials flow from
// a build or its caller to the other process.
func (routes *ServiceRoutes) buildLookup(ctx context.Context, region, target string, query url.Values, body []byte) ([]byte, error) {
	sig, ok := ctx.Value(routedSignatureKey{}).(sdkSignature)
	if !ok || sig.service != "codebuild" || sig.key != "TCSIMOPERATOR" || sig.region != region ||
		routes == nil || !routes.delegatedProjects || routes.emulator == nil {
		return nil, errProjectOwner
	}
	now := time.Now().UTC()
	date := now.Format("20060102")
	h := make(http.Header)
	h.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	scope := sdkSignature{region: region, date: date, headers: "content-type;x-amz-date"}
	if query != nil {
		scope.service = "iam"
		h.Set("Content-Type", "application/x-www-form-urlencoded")
		query.Set("Action", target)
		query.Set("Version", routeVersions["iam"])
		body = []byte(query.Encode())
	} else {
		scope.service = "codebuild"
		scope.headers += ";x-amz-target"
		h.Set("Content-Type", "application/x-amz-json-1.1")
		h.Set("X-Amz-Target", routeTargets["codebuild"]+target)
	}
	scope.scope = date + "/" + region + "/" + scope.service + "/aws4_request"
	resp, err := routes.emulator.send(ctx, scope, "POST", "/", "", h, body)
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

func (routes *ServiceRoutes) BuildProjectReader() catalog.BuildProjectReader {
	if routes == nil || !routes.delegatedProjects {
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
