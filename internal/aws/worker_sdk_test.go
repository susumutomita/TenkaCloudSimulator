package aws

import (
	"context"
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestBuildActionsAreIndependent(t *testing.T) {
	// No bundle of services or sample workflow may be a prerequisite for a
	// single operation. Each adapter needs only its own compatible owner.
	for _, tc := range []struct {
		action, service string
		external, child bool
	}{
		{"s3:PutObject", "s3", true, false}, {"s3:GetObject", "s3", true, false},
		{"dynamodb:PutItem", "dynamodb", true, false}, {"dynamodb:GetItem", "dynamodb", true, false},
		{"ssm:GetParameter", "ssm", false, false},
		{"codebuild:BatchGetBuilds", "codebuild", false, false},
		{"codebuild:StartBuild", "codebuild", false, true},
	} {
		t.Run(tc.action, func(t *testing.T) {
			actions := make(BuildActions)
			if err := actions.Allow(tc.action); err != nil {
				t.Fatal(err)
			}
			if len(actions) != 1 || actions.Allow(tc.action) == nil {
				t.Fatal("implicit or duplicate grant")
			}
			routes := &ServiceRoutes{external: map[string]bool{tc.service: tc.external}}
			if tc.external {
				routes.emulator = &localEmulator{}
			}
			if err := routes.CheckBuildActions(actions, tc.child); err != nil {
				t.Fatal(err)
			}
			routes.external[tc.service] = !tc.external
			if routes.CheckBuildActions(actions, tc.child) == nil {
				t.Fatal("accepted wrong owner")
			}
		})
	}
	for _, action := range []string{"", "*", "s3:*", "s3:ListBucket", "s3:GetObject,dynamodb:PutItem"} {
		if make(BuildActions).Allow(action) == nil {
			t.Fatalf("accepted %q", action)
		}
	}
}

func TestBuildSDKSeparateAuthorityAndProtocol(t *testing.T) {
	ctx := context.WithValue(context.Background(), routedSignatureKey{}, sdkSignature{key: "TCSIMOPERATOR", service: "codebuild", region: "us-east-1"})
	sdk := workerSDK{routes: &ServiceRoutes{external: map[string]bool{"s3": true}, emulator: &localEmulator{}}}
	checks := 0
	stopped := func(context.Context, func(*sql.Tx, catalog.BuildIdentity) error) error {
		checks++
		return errors.New("stopped")
	}
	if sdk.bind(ctx, nil, stopped) != nil {
		t.Fatal("worker must have no SDK by default")
	}
	call := sdk.bind(ctx, BuildActions{"s3:GetObject": true}, stopped)
	for _, tc := range []struct {
		line           string
		binary, active bool
	}{
		{"us-east-1\ns3\nS3.PutObject\n", true, false},
		{"us-west-2\ns3\nS3.GetObject\n", true, false},
		{"us-east-1\nssm\nS3.GetObject\n", true, false},
		{"us-east-1\ndynamodb\nDynamoDB_20120810.GetItem\n{}", false, false},
		{"us-east-1\ns3\nS3.HeadObject\n", true, true},
		{"us-east-1\ns3\nS3.GetObject\n", true, true},
	} {
		frame, err := decodeWorkerFrame([]byte(tc.line), tc.binary)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeWorkerFrame([]byte(tc.line), !tc.binary); err == nil {
			t.Fatal("wrong size class")
		}
		before := checks
		if status, _ := call(frame); status != 403 || (checks != before) != tc.active {
			t.Errorf("unexpected admission for %q", tc.line)
		}
	}
}

func TestBuildObjectMetadataIndependentOfArtifact(t *testing.T) {
	for _, value := range []string{"text/csv; charset=utf-8", "image/webp", "application/vnd.example+json", "application/octet-stream"} {
		if !validObjectMediaType(value) {
			t.Errorf("rejected %q", value)
		}
	}
	for _, value := range []string{"", "text", "text/*", "text/plain\ninvalid", "text/csv; x=", "text/" + strings.Repeat("a", 508)} {
		if validObjectMediaType(value) {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestBuildProjectRouteIsIndependentOfSource(t *testing.T) {
	if err := buildProjectRoutes.validate(&ServiceRoutes{external: map[string]bool{"iam": true, "s3": false}}); err != nil {
		t.Fatal(err)
	}
	native, err := NewServiceRoutes([]string{"*=tenka"}, "")
	if err != nil || native.buildProjectReader() != nil || native.CodeBuildSource() == nil {
		t.Fatal("wildcard changed project ownership")
	}
}

func TestBuildLogOwnerIndependentOfProjectOwner(t *testing.T) {
	for _, delegated := range []bool{false, true} {
		routes := &ServiceRoutes{external: map[string]bool{
			"codebuild": false, buildProjectGroup: delegated, "iam": delegated,
		}, emulator: &localEmulator{}}
		store := &CloudWatchLogsStore{}
		if routes.CodeBuildLogs(store) != nil {
			t.Fatal("enabled Logs without a route")
		}
		for _, external := range []bool{false, true} {
			routes.external["logs"] = external
			writer := routes.CodeBuildLogs(store)
			if writer == nil {
				t.Fatalf("unavailable writer for delegated projects=%t, delegated logs=%t", delegated, external)
			}
			if !external {
				continue
			}
			for _, sig := range []sdkSignature{
				{},
				{key: "participant", service: "codebuild", region: "us-east-1"},
				{key: "TCSIMOPERATOR", service: "logs", region: "us-east-1"},
				{key: "TCSIMOPERATOR", service: "codebuild", region: "us-west-2"},
			} {
				ctx := context.WithValue(t.Context(), routedSignatureKey{}, sig)
				emit, err := writer(ctx, nil, catalog.BuildLogEvent{Region: "us-east-1", Role: "example"})
				if emit != nil || err != nil {
					t.Fatal("delegated writer must reject mismatched authority before any role lookup")
				}
			}
		}
	}
}

// The build catalog may ask for a source or submit a job. It must never
// decode SDK calls or decide where a downstream operation is routed.
func TestCodeBuildCatalogHasNoWorkerProtocol(t *testing.T) {
	files, err := filepath.Glob("catalog/codebuild*.go")
	if err != nil || len(files) == 0 {
		t.Fatal("missing build catalog sources")
	}
	// Keep SDK callbacks out of the catalog composition API as well as
	// the build handlers. The provider receives one job and its session.
	cfg := reflect.TypeFor[catalog.Config]()
	for i := 0; i < cfg.NumField(); i++ {
		field := cfg.Field(i)
		if !strings.Contains(field.Name, "Build") && !strings.Contains(field.Name, "Worker") {
			continue
		}
		switch field.Name {
		case "BuildRunner", "BuildHistoryEnv", "CodeBuildSource", "BuildProject", "CodeBuildLogs":
		// Container builds are submitted as a job as well. The provider's build
		// host owns the container, the role session and every SDK request.
		case "BuildContainers":
		// Amazon GameLift Servers game server builds, not CodeBuild: a local S3
		// read check the provider binds, like the other catalog storage bridges.
		case "GameLiftBuildObject":
		default:
			t.Errorf("unexpected catalog dependency %s, bind SDK calls in the provider", field.Name)
		}
	}
	files = append(files, "catalog/engine.go")
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, _ := strconv.Unquote(lit.Value)
			for target, op := range workerOperations {
				if strings.Contains(value, target) || strings.EqualFold(value, op.action) {
					t.Errorf("%s contains an SDK target or grant for %s, use the worker adapter", fset.Position(lit.Pos()), target)
				}
			}
			return true
		})
	}
}
