package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type LambdaPermissionStore struct{ db *sql.DB }

// LambdaPrincipal is one service, or everyone, which a policy writes as "*".
type LambdaPrincipal map[string]string

var everyone = LambdaPrincipal{"AWS": "*"}

func (p LambdaPrincipal) MarshalJSON() ([]byte, error) {
	if p["AWS"] == "*" {
		return []byte(`"*"`), nil
	}
	return json.Marshal(map[string]string(p))
}

func (p *LambdaPrincipal) UnmarshalJSON(data []byte) error {
	if string(data) == `"*"` {
		*p = everyone
		return nil
	}
	return json.Unmarshal(data, (*map[string]string)(p))
}

type LambdaResourceStatement struct {
	Sid       string                       `json:"Sid"`
	Effect    string                       `json:"Effect"`
	Principal LambdaPrincipal              `json:"Principal"`
	Action    string                       `json:"Action"`
	Resource  string                       `json:"Resource"`
	Condition map[string]map[string]string `json:"Condition"`
}
type LambdaResourcePolicy struct {
	Version   string                    `json:"Version"`
	ID        string                    `json:"Id"`
	Statement []LambdaResourceStatement `json:"Statement"`
}

func NewLambdaPermissionStore(db *sql.DB) (*LambdaPermissionStore, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_lambda_resource_policies(region TEXT NOT NULL,function_name TEXT NOT NULL,revision TEXT NOT NULL,document TEXT NOT NULL,PRIMARY KEY(region,function_name),FOREIGN KEY(region,function_name) REFERENCES aws_lambda_functions(region,name) ON DELETE CASCADE);`)
	return &LambdaPermissionStore{db: db}, err
}

var lambdaStatementID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
var apiLocalID = regexp.MustCompile(`^[a-f0-9]{10}$`)
var apiSourceStage = regexp.MustCompile(`^[a-zA-Z0-9_*?-]{1,128}$`)
var apiSourceMethod = regexp.MustCompile(`^[A-Z*?]{1,16}$`)

func localAPISource(region, source string) bool {
	prefix := "arn:aws:execute-api:" + region + ":000000000000:"
	if !strings.HasPrefix(source, prefix) || len(source) > 1024 || !utf8.ValidString(source) {
		return false
	}
	fields := strings.SplitN(strings.TrimPrefix(source, prefix), "/", 4)
	if len(fields) != 4 || !apiLocalID.MatchString(fields[0]) || !apiSourceStage.MatchString(fields[1]) || !apiSourceMethod.MatchString(fields[2]) {
		return false
	}
	for _, r := range fields[3] {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}
func lambdaPolicyRead(ctx context.Context, query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, region, name string) (LambdaResourcePolicy, string, error) {
	var exists int
	if err := query.QueryRowContext(ctx, "SELECT 1 FROM aws_lambda_functions WHERE region=? AND name=?", region, name).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return LambdaResourcePolicy{}, "", apiFailure("ResourceNotFoundException", "Function not found.")
		}
		return LambdaResourcePolicy{}, "", err
	}
	var revision, data string
	err := query.QueryRowContext(ctx, "SELECT revision,document FROM aws_lambda_resource_policies WHERE region=? AND function_name=?", region, name).Scan(&revision, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return LambdaResourcePolicy{Version: "2012-10-17", ID: "default", Statement: []LambdaResourceStatement{}}, "", nil
	}
	if err != nil {
		return LambdaResourcePolicy{}, "", err
	}
	var policy LambdaResourcePolicy
	err = json.Unmarshal([]byte(data), &policy)
	return policy, revision, err
}
func (s *LambdaPermissionStore) Policy(ctx context.Context, region, name string) (LambdaResourcePolicy, string, error) {
	return lambdaPolicyRead(ctx, s.db, region, name)
}
func (s *LambdaPermissionStore) Add(ctx context.Context, region, name, sid, principal, action, source, revision string) (LambdaResourceStatement, error) {
	return s.add(ctx, region, name, sid, lambdaGrant{Principal: principal, Action: action, SourceARN: source}, revision)
}
func (s *LambdaPermissionStore) add(ctx context.Context, region, name, sid string, grant lambdaGrant, revision string) (LambdaResourceStatement, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LambdaResourceStatement{}, err
	}
	defer tx.Rollback()
	result, err := addTx(ctx, tx, region, name, sid, grant, revision)
	if err != nil {
		return LambdaResourceStatement{}, err
	}
	return result, tx.Commit()
}

// lambdaGrant is what a statement lets one principal do with a function.
type lambdaGrant struct {
	Principal, Action, SourceARN, FunctionURLAuthType string
	InvokedViaFunctionURL                             bool
}

// statement admits two kinds of grant: a service invokes the function for one
// local source, or everyone uses the URL of the function. A public URL needs a
// statement for each of its two actions.
// https://docs.aws.amazon.com/lambda/latest/dg/urls-auth.html
func (g lambdaGrant) statement(region, name, sid string) (LambdaResourceStatement, error) {
	statement := LambdaResourceStatement{Sid: sid, Effect: "Allow", Action: g.Action, Resource: lambdaARN(region, name), Condition: map[string]map[string]string{}}
	if !lambdaStatementID.MatchString(sid) {
		return statement, apiFailure("InvalidParameterValueException", "Use a statement ID of 1 to 100 letters, digits, hyphens and underscores.")
	}
	if g.Principal == "*" {
		if g.SourceARN != "" || g.FunctionURLAuthType != "" && g.FunctionURLAuthType != "NONE" ||
			!(g.Action == "lambda:InvokeFunctionUrl" && g.FunctionURLAuthType == "NONE" && !g.InvokedViaFunctionURL || g.Action == "lambda:InvokeFunction" && g.InvokedViaFunctionURL) {
			return statement, apiFailure("InvalidParameterValueException", "Everyone may only use a function URL: lambda:InvokeFunctionUrl with FunctionUrlAuthType NONE, or lambda:InvokeFunction with InvokedViaFunctionUrl.")
		}
		statement.Principal = everyone
		if g.FunctionURLAuthType != "" {
			statement.Condition["StringEquals"] = map[string]string{"lambda:FunctionUrlAuthType": g.FunctionURLAuthType}
		}
		if g.InvokedViaFunctionURL {
			statement.Condition["Bool"] = map[string]string{"lambda:InvokedViaFunctionUrl": "true"}
		}
		return statement, nil
	}
	local := lambdaServiceSources[g.Principal]
	if local == nil || !local(region, g.SourceARN) || g.Action != "lambda:InvokeFunction" || g.FunctionURLAuthType != "" || g.InvokedViaFunctionURL {
		return statement, apiFailure("InvalidParameterValueException", "Use a bounded local API Gateway, Elastic Load Balancing target group, VPC Lattice target group or AWS IoT rule SourceArn and InvokeFunction permission.")
	}
	statement.Principal = LambdaPrincipal{"Service": g.Principal}
	statement.Condition["ArnLike"] = map[string]string{"AWS:SourceArn": g.SourceARN}
	return statement, nil
}
func addTx(ctx context.Context, tx *sql.Tx, region, name, sid string, grant lambdaGrant, revision string) (LambdaResourceStatement, error) {
	statement, err := grant.statement(region, name, sid)
	if err != nil {
		return LambdaResourceStatement{}, err
	}
	policy, current, err := lambdaPolicyRead(ctx, tx, region, name)
	if err != nil {
		return LambdaResourceStatement{}, err
	}
	if revision != "" && revision != current {
		return LambdaResourceStatement{}, apiFailure("PreconditionFailedException", "Resource policy revision changed.")
	}
	for _, statement := range policy.Statement {
		if statement.Sid == sid {
			return LambdaResourceStatement{}, apiFailure("ResourceConflictException", "Statement already exists.")
		}
	}
	if len(policy.Statement) >= 20 {
		return LambdaResourceStatement{}, apiFailure("PolicyLengthExceededException", "Local resource policy supports at most20statements.")
	}
	policy.Statement = append(policy.Statement, statement)
	data, _ := json.Marshal(policy)
	if len(data) > 20<<10 {
		return LambdaResourceStatement{}, apiFailure("PolicyLengthExceededException", "Resource policy exceeds20KiB.")
	}
	next, err := s3NewID()
	if err != nil {
		return LambdaResourceStatement{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO aws_lambda_resource_policies(region,function_name,revision,document) VALUES(?,?,?,?) ON CONFLICT(region,function_name) DO UPDATE SET revision=excluded.revision,document=excluded.document", region, name, next, string(data))
	if err != nil {
		return LambdaResourceStatement{}, err
	}
	return statement, nil
}
func (s *LambdaPermissionStore) AllowsAPI(ctx context.Context, region, name, source string) (bool, error) {
	if !localAPISource(region, source) || strings.ContainsAny(source, "*?") {
		return false, nil
	}
	policy, _, err := s.Policy(ctx, region, name)
	if err != nil {
		return false, err
	}
	return lambdaPolicyAllowsAPI(policy, region, name, source), nil
}
func lambdaPolicyAllowsAPI(policy LambdaResourcePolicy, region, name, source string) bool {
	return lambdaPolicyAllows(policy, region, name, lambdaAPIPrincipal, source)
}

const (
	lambdaAPIPrincipal     = "apigateway.amazonaws.com"
	lambdaELBPrincipal     = "elasticloadbalancing.amazonaws.com"
	lambdaLatticePrincipal = "vpc-lattice.amazonaws.com"
	lambdaIoTPrincipal     = "iot.amazonaws.com"
)

// lambdaServiceSources names the service principals a function can be shared
// with and the local SourceArn, or ArnLike pattern, each of them may carry.
var lambdaServiceSources = map[string]func(region, source string) bool{
	lambdaAPIPrincipal: localAPISource,
	lambdaELBPrincipal: func(region, source string) bool {
		return localTargetGroupSource(elbPrefix(region), source)
	},
	lambdaLatticePrincipal: func(region, source string) bool {
		return localTargetGroupSource("arn:aws:vpc-lattice:"+region+":000000000000:", source)
	},
	lambdaIoTPrincipal: func(region, source string) bool {
		rule, ok := strings.CutPrefix(source, "arn:aws:iot:"+region+":000000000000:rule/")
		return ok && lambdaIoTRule.MatchString(rule)
	},
}

// lambdaIoTRule is the name of an AWS IoT rule or an ArnLike pattern over names.
var lambdaIoTRule = regexp.MustCompile(`^[a-zA-Z0-9_*?]{1,128}$`)

// localTargetGroupSource admits a target group ARN under a service's local
// prefix or an ArnLike pattern over target group names and IDs. No other
// resource of the service is a source.
func localTargetGroupSource(prefix, source string) bool {
	rest, ok := strings.CutPrefix(source, prefix+"targetgroup/")
	if !ok || rest == "" || len(source) > 1024 {
		return false
	}
	for _, r := range rest {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-/*?", r)) {
			return false
		}
	}
	return true
}

// lambdaPolicyAllows requires a concrete local source and a statement of the
// function's own resource policy that lets the service invoke it for that source.
func lambdaPolicyAllows(policy LambdaResourcePolicy, region, name, principal, source string) bool {
	local := lambdaServiceSources[principal]
	if local == nil || !local(region, source) || strings.ContainsAny(source, "*?") {
		return false
	}
	for _, statement := range policy.Statement {
		if statement.Effect != "Allow" || statement.Principal["Service"] != principal || statement.Action != "lambda:InvokeFunction" || statement.Resource != lambdaARN(region, name) {
			continue
		}
		pattern := statement.Condition["ArnLike"]["AWS:SourceArn"]
		if !local(region, pattern) {
			continue
		}
		if core.Evaluate(core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"lambda:InvokeFunction"}, Resource: core.StringList{pattern}}}}, "lambda:InvokeFunction", source) == "allowed" {
			return true
		}
	}
	return false
}

// lambdaPolicyAllowsURL reports whether everyone may use the URL of the function.
func lambdaPolicyAllowsURL(policy LambdaResourcePolicy, region, name string) bool {
	allowed := func(action string) bool {
		return slices.ContainsFunc(policy.Statement, func(s LambdaResourceStatement) bool {
			return s.Effect == "Allow" && s.Principal["AWS"] == "*" && s.Action == action && s.Resource == lambdaARN(region, name)
		})
	}
	return allowed("lambda:InvokeFunctionUrl") && allowed("lambda:InvokeFunction")
}

// lambdaPolicyAllowsELB requires an exact concrete target group source and a
// matching Elastic Load Balancing service statement on this function.
func lambdaPolicyAllowsELB(policy LambdaResourcePolicy, region, name, source string) bool {
	return elbTGARNPattern.MatchString(source) && lambdaPolicyAllows(policy, region, name, lambdaELBPrincipal, source)
}

func (s *LambdaPermissionStore) Remove(ctx context.Context, region, name, sid, revision string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = removeTx(ctx, tx, region, name, sid, revision); err != nil {
		return err
	}
	return tx.Commit()
}
func removeTx(ctx context.Context, tx *sql.Tx, region, name, sid, revision string) error {
	var err error
	policy, current, err := lambdaPolicyRead(ctx, tx, region, name)
	if err != nil {
		return err
	}
	if revision != "" && revision != current {
		return apiFailure("PreconditionFailedException", "Resource policy revision changed.")
	}
	index := -1
	for i, statement := range policy.Statement {
		if statement.Sid == sid {
			index = i
			break
		}
	}
	if index < 0 {
		return apiFailure("ResourceNotFoundException", "Statement not found.")
	}
	policy.Statement = append(policy.Statement[:index], policy.Statement[index+1:]...)
	next, err := s3NewID()
	if err != nil {
		return err
	}
	data, _ := json.Marshal(policy)
	if _, err = tx.ExecContext(ctx, "UPDATE aws_lambda_resource_policies SET revision=?,document=? WHERE region=? AND function_name=?", next, string(data), region, name); err != nil {
		return err
	}
	return nil
}
