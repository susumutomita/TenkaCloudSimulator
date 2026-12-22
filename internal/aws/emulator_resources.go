package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EmulatorResourcesPath lists what the AWS Emulator stores for the services
// that it owns. The caller of ServeEmulatorResources authorizes the operator.
const EmulatorResourcesPath = "/_simulator/v1/emulator-resources/"

const (
	resourceItemLimit = 500
	resourceDeadline  = 25 * time.Second
)

// resourceItem holds the few attributes that the console shows. It never
// holds an address or a credential of the AWS Emulator.
type resourceItem map[string]any

// resourceListing reads one page of a service's main resource. route is the
// delegation that owns the calls. An empty next token ends the list.
type resourceListing struct {
	route  string
	global bool
	page   func(read resourceReader, token string) (items []resourceItem, next string, err error)
}

var resourceListings = map[string]resourceListing{
	"cloudformation": {"cloudformation", false, listStacks},
	"codebuild":      {buildProjectGroup, false, listBuildProjects},
	"cognito-idp":    {"cognito-idp", false, listUserPools},
	"dynamodb":       {"dynamodb", false, listTables},
	"iam":            {"iam", true, listRoles},
	"lambda":         {"lambda", false, listFunctions},
	"logs":           {"logs", false, listLogGroups},
	"s3":             {"s3", true, listBuckets},
	"states":         {"states", false, listStateMachines},
}

// delegated reports whether the AWS Emulator keeps the listed resources.
func (r *ServiceRoutes) delegated(l resourceListing) bool {
	return r != nil && r.emulator != nil && (r.external[l.route] || l.route == buildProjectGroup && r.external["codebuild"])
}

// EmulatorResources names the services whose resources the AWS Emulator keeps.
// The value is "all", or "part" when Tenka still owns the rest of the service.
func (r *ServiceRoutes) EmulatorResources() map[string]string {
	services := map[string]string{}
	for service, listing := range resourceListings {
		if !r.delegated(listing) {
			continue
		}
		services[service] = "all"
		if !r.external[service] {
			services[service] = "part"
		}
	}
	return services
}

// ServeEmulatorResources answers with the resources of the service that the
// path names.
func (r *ServiceRoutes) ServeEmulatorResources(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		resourceError(w, http.StatusMethodNotAllowed, "This resource is read-only.")
		return
	}
	service := strings.TrimPrefix(req.URL.Path, EmulatorResourcesPath)
	listing, ok := resourceListings[service]
	region := req.URL.Query().Get("region")
	switch {
	case !ok:
		resourceError(w, http.StatusNotFound, "Resources of this service cannot be listed.")
		return
	case !resourceRegion.MatchString(region):
		resourceError(w, http.StatusBadRequest, "Name one AWS Region.")
		return
	case !r.delegated(listing):
		resourceError(w, http.StatusConflict, "The AWS Emulator does not own this service.")
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), resourceDeadline)
	defer cancel()
	signed := region
	if listing.global {
		signed = "us-east-1"
	}
	items, truncated, err := listing.read(func(call resourceCall, answer any) error {
		return r.emulator.readResources(ctx, signed, call, answer)
	})
	if err != nil {
		resourceError(w, http.StatusBadGateway, resourceFailure(err))
		return
	}
	resourceAnswer(w, http.StatusOK, map[string]any{"Service": service, "Region": region, "Items": items, "Truncated": truncated})
}

var resourceRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)

func resourceAnswer(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func resourceError(w http.ResponseWriter, status int, message string) {
	resourceAnswer(w, status, map[string]string{"error": message})
}

var resourceErrorCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,99}$`)

// resourceFailure tells the operator which call failed. An error message of
// the AWS Emulator can hold its address, so only its code is repeated.
func resourceFailure(err error) string {
	var failure resourceRefusal
	if errors.As(err, &failure) && resourceErrorCode.MatchString(failure.code) {
		return fmt.Sprintf("The AWS Emulator refused %s: %s.", failure.operation, failure.code)
	}
	if errors.As(err, &failure) {
		return fmt.Sprintf("The AWS Emulator refused %s.", failure.operation)
	}
	return "The AWS Emulator is unavailable or gave an invalid answer."
}

// read follows the pages up to the display limit. A token that repeats would
// never end the list.
func (l resourceListing) read(read resourceReader) (items []resourceItem, truncated bool, err error) {
	items = []resourceItem{}
	for token := ""; ; {
		page, next, err := l.page(read, token)
		if err != nil {
			return nil, false, err
		}
		items = append(items, page...)
		if len(items) > resourceItemLimit {
			return items[:resourceItemLimit], true, nil
		}
		if next == "" {
			return items, false, nil
		}
		if len(items) == resourceItemLimit {
			return items, true, nil
		}
		if next == token {
			return nil, false, errors.New("the AWS Emulator repeated a page token")
		}
		token = next
	}
}

func epochTime(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	return time.UnixMilli(int64(seconds * 1000)).UTC().Format(time.RFC3339)
}

// resourceCall is one read of the AWS Emulator. A service of the AWS JSON
// protocol takes the input, and another one takes the parameters. Only a REST
// service has a path.
type resourceCall struct {
	service, operation, path string
	parameters               url.Values
	input                    map[string]any
}

type resourceReader func(call resourceCall, answer any) error

// resourceRefusal is an error that the AWS Emulator reported for one call.
type resourceRefusal struct{ operation, code string }

func (e resourceRefusal) Error() string {
	return "the AWS Emulator refused " + e.operation + ": " + e.code
}

var errNoResourceList = errors.New("the AWS Emulator answered without a list")

// readResources sends the call as the AWS Emulator's operator.
func (e *localEmulator) readResources(ctx context.Context, region string, call resourceCall, answer any) error {
	now := time.Now().UTC()
	signature := sdkSignature{service: call.service, region: region, date: now.Format("20060102"), headers: "x-amz-date"}
	signature.scope = signature.date + "/" + region + "/" + call.service + "/aws4_request"
	headers := http.Header{"X-Amz-Date": {now.Format("20060102T150405Z")}}
	method, path, query, body, decode := http.MethodPost, "/", "", []byte(nil), xml.Unmarshal
	switch {
	case routeTargets[call.service] != "":
		decode = json.Unmarshal
		headers.Set("Content-Type", "application/x-amz-json-"+awsJSONVersion(call.service))
		headers.Set("X-Amz-Target", routeTargets[call.service]+call.operation)
		signature.headers += ";content-type;x-amz-target"
		var err error
		if body, err = json.Marshal(call.input); err != nil {
			return err
		}
	case routeVersions[call.service] != "":
		headers.Set("Content-Type", "application/x-www-form-urlencoded")
		signature.headers += ";content-type"
		form := url.Values{"Action": {call.operation}, "Version": {routeVersions[call.service]}}
		for name, values := range call.parameters {
			form[name] = values
		}
		body = []byte(form.Encode())
	default:
		if call.service == "lambda" {
			decode = json.Unmarshal
		}
		// A signature covers the query with %20 in place of a plus sign.
		method, path, query = http.MethodGet, call.path, strings.ReplaceAll(call.parameters.Encode(), "+", "%20")
	}
	response, err := e.send(ctx, signature, method, path, query, headers, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, routeObjectLimit+1))
	if err != nil || len(data) > routeObjectLimit {
		return errors.New("the AWS Emulator gave an incomplete answer")
	}
	if response.StatusCode == http.StatusOK {
		return decode(data, answer)
	}
	var failure struct {
		Type   string `json:"__type" xml:"-"`
		Code   string `json:"-"`
		Nested string `json:"-" xml:"Error>Code"`
	}
	_ = decode(data, &failure) // Without a code, the operation says enough.
	code := failure.Type[strings.LastIndexByte(failure.Type, '#')+1:] + failure.Nested + failure.Code
	if code == "" {
		code, _, _ = strings.Cut(response.Header.Get("X-Amzn-ErrorType"), ":")
	}
	return resourceRefusal{call.operation, code}
}

// withToken adds a page token to the input of an AWS JSON call.
func withToken(input map[string]any, name, token string) map[string]any {
	if token != "" {
		input[name] = token
	}
	return input
}

func pageToken(name, token string) url.Values {
	if token == "" {
		return nil
	}
	return url.Values{name: {token}}
}

func listStacks(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		Result struct {
			Stacks *struct {
				Members []struct{ StackName, StackStatus, CreationTime, LastUpdatedTime, Description string } `xml:"member"`
			}
			Next string `xml:"NextToken"`
		} `xml:"DescribeStacksResult"`
	}
	if err := read(resourceCall{service: "cloudformation", operation: "DescribeStacks", parameters: pageToken("NextToken", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Result.Stacks == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Result.Stacks.Members))
	for i, s := range answer.Result.Stacks.Members {
		items[i] = resourceItem{"name": s.StackName, "status": s.StackStatus, "created": s.CreationTime, "modified": s.LastUpdatedTime, "description": s.Description}
	}
	return items, answer.Result.Next, nil
}

func listRoles(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		Result struct {
			Roles *struct {
				Members []struct{ RoleName, Path, CreateDate, Description string } `xml:"member"`
			}
			More bool   `xml:"IsTruncated"`
			Next string `xml:"Marker"`
		} `xml:"ListRolesResult"`
	}
	if err := read(resourceCall{service: "iam", operation: "ListRoles", parameters: pageToken("Marker", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Result.Roles == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Result.Roles.Members))
	for i, r := range answer.Result.Roles.Members {
		items[i] = resourceItem{"name": r.RoleName, "path": r.Path, "created": r.CreateDate, "description": r.Description}
	}
	if !answer.Result.More {
		return items, "", nil
	}
	return items, answer.Result.Next, nil
}

func listBuckets(read resourceReader, token string) ([]resourceItem, string, error) {
	// S3 names a bucket's Region only in an answer that has pages.
	parameters := url.Values{"max-buckets": {strconv.Itoa(resourceItemLimit)}}
	if token != "" {
		parameters.Set("continuation-token", token)
	}
	var answer struct {
		Buckets *struct {
			Members []struct{ Name, CreationDate, BucketRegion string } `xml:"Bucket"`
		}
		Next string `xml:"ContinuationToken"`
	}
	if err := read(resourceCall{service: "s3", operation: "ListBuckets", path: "/", parameters: parameters}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Buckets == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Buckets.Members))
	for i, b := range answer.Buckets.Members {
		items[i] = resourceItem{"name": b.Name, "region": b.BucketRegion, "created": b.CreationDate}
	}
	return items, answer.Next, nil
}

func listFunctions(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		Functions []struct {
			FunctionName, Runtime, PackageType, LastModified, Description string
			MemorySize, Timeout                                           int
		}
		NextMarker string
	}
	if err := read(resourceCall{service: "lambda", operation: "ListFunctions", path: "/2015-03-31/functions", parameters: pageToken("Marker", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Functions == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Functions))
	for i, f := range answer.Functions {
		runtime := f.Runtime
		if runtime == "" {
			runtime = f.PackageType
		}
		items[i] = resourceItem{"name": f.FunctionName, "runtime": runtime, "memory": f.MemorySize, "timeout": f.Timeout, "modified": f.LastModified, "description": f.Description}
	}
	return items, answer.NextMarker, nil
}

func listTables(read resourceReader, token string) ([]resourceItem, string, error) {
	var names struct {
		TableNames             []string
		LastEvaluatedTableName string
	}
	if err := read(resourceCall{service: "dynamodb", operation: "ListTables", input: withToken(map[string]any{}, "ExclusiveStartTableName", token)}, &names); err != nil {
		return nil, "", err
	}
	if names.TableNames == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, 0, len(names.TableNames))
	for _, name := range names.TableNames {
		var answer struct {
			Table struct {
				TableStatus           string
				CreationDateTime      float64
				ItemCount             int64
				BillingModeSummary    struct{ BillingMode string }
				ProvisionedThroughput struct{ ReadCapacityUnits int64 }
			}
		}
		err := read(resourceCall{service: "dynamodb", operation: "DescribeTable", input: map[string]any{"TableName": name}}, &answer)
		var failure resourceRefusal
		if errors.As(err, &failure) && failure.code == "ResourceNotFoundException" {
			continue // Deleted since ListTables.
		}
		if err != nil {
			return nil, "", err
		}
		billing := answer.Table.BillingModeSummary.BillingMode
		if billing == "" && answer.Table.ProvisionedThroughput.ReadCapacityUnits > 0 {
			billing = "PROVISIONED"
		}
		items = append(items, resourceItem{"name": name, "status": answer.Table.TableStatus, "items": answer.Table.ItemCount, "billing": billing, "created": epochTime(answer.Table.CreationDateTime)})
	}
	return items, names.LastEvaluatedTableName, nil
}

func listUserPools(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		UserPools []struct {
			Id, Name                       string
			CreationDate, LastModifiedDate float64
		}
		NextToken string
	}
	if err := read(resourceCall{service: "cognito-idp", operation: "ListUserPools", input: withToken(map[string]any{"MaxResults": 60}, "NextToken", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.UserPools == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.UserPools))
	for i, p := range answer.UserPools {
		items[i] = resourceItem{"name": p.Name, "id": p.Id, "created": epochTime(p.CreationDate), "modified": epochTime(p.LastModifiedDate)}
	}
	return items, answer.NextToken, nil
}

func listBuildProjects(read resourceReader, token string) ([]resourceItem, string, error) {
	var names struct {
		Projects  []string
		NextToken string
	}
	if err := read(resourceCall{service: "codebuild", operation: "ListProjects", input: withToken(map[string]any{}, "nextToken", token)}, &names); err != nil {
		return nil, "", err
	}
	if names.Projects == nil {
		return nil, "", errNoResourceList
	}
	if len(names.Projects) == 0 {
		return nil, names.NextToken, nil
	}
	var answer struct {
		Projects []struct {
			Name, Description     string
			Source                struct{ Type string }
			Environment           struct{ Image string }
			Created, LastModified float64
		}
	}
	if err := read(resourceCall{service: "codebuild", operation: "BatchGetProjects", input: map[string]any{"names": names.Projects}}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Projects == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Projects))
	for i, p := range answer.Projects {
		items[i] = resourceItem{"name": p.Name, "source": p.Source.Type, "image": p.Environment.Image, "created": epochTime(p.Created), "modified": epochTime(p.LastModified), "description": p.Description}
	}
	return items, names.NextToken, nil
}

func listStateMachines(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		StateMachines []struct {
			Name, Type, StateMachineArn string
			CreationDate                float64
		}
		NextToken string
	}
	if err := read(resourceCall{service: "states", operation: "ListStateMachines", input: withToken(map[string]any{}, "nextToken", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.StateMachines == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.StateMachines))
	for i, m := range answer.StateMachines {
		items[i] = resourceItem{"name": m.Name, "type": m.Type, "created": epochTime(m.CreationDate), "arn": m.StateMachineArn}
	}
	return items, answer.NextToken, nil
}

func listLogGroups(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		LogGroups []struct {
			LogGroupName              string
			RetentionInDays           int
			StoredBytes, CreationTime int64
		}
		NextToken string
	}
	if err := read(resourceCall{service: "logs", operation: "DescribeLogGroups", input: withToken(map[string]any{}, "nextToken", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.LogGroups == nil {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.LogGroups))
	for i, g := range answer.LogGroups {
		items[i] = resourceItem{"name": g.LogGroupName, "retention": g.RetentionInDays, "bytes": g.StoredBytes, "created": epochTime(float64(g.CreationTime) / 1000)}
	}
	return items, answer.NextToken, nil
}
