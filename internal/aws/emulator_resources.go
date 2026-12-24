package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// EmulatorResourcesPath lists what the AWS Emulator stores for the services
// that it owns. The caller of ServeEmulatorResources authorizes the operator.
const EmulatorResourcesPath = "/_simulator/v1/emulator-resources/"

const resourceItemLimit = 500

// resourceDeadline bounds all calls for one list together.
var resourceDeadline = 25 * time.Second

// resourceItem holds the few attributes that the console shows. It never
// holds an address or a credential of the AWS Emulator. A measurement that the
// emulator leaves out is null, because zero is a value of its own.
type resourceItem map[string]any

// buildBatchLimit is the most names that one BatchGetProjects call takes.
const buildBatchLimit = 100

// homeKey holds the Region that the ID or ARN of an item names, or nothing if
// that identity does not fit the item. The console does not get this attribute.
const homeKey = "home"

// resourceListing reads one page of a service's main resource. route is the
// delegation that owns the calls. An empty next token ends the list. Where a
// page has only names, describe turns them into items. A resource that has been
// deleted since then has none.
type resourceListing struct {
	route  string
	global bool
	// The AWS Emulator lists these resources of every Region in each one.
	everyRegion bool
	// Two of these resources in one Region never have the same name.
	uniqueName bool
	page       func(read resourceReader, token string) (items []resourceItem, next string, err error)
	describe   func(read resourceReader, named []resourceItem) ([]resourceItem, error)
}

var resourceListings = map[string]resourceListing{
	"cloudformation": {route: "cloudformation", uniqueName: true, page: listStacks},
	"codebuild":      {route: buildProjectGroup, everyRegion: true, page: listBuildProjects, describe: describeBuildProjects},
	"cognito-idp":    {route: "cognito-idp", everyRegion: true, page: listUserPools},
	"dynamodb":       {route: "dynamodb", page: listTables, describe: describeTables},
	"iam":            {route: "iam", global: true, page: listRoles},
	"lambda":         {route: "lambda", page: listFunctions},
	"logs":           {route: "logs", everyRegion: true, page: listLogGroups},
	"s3":             {route: "s3", global: true, page: listBuckets},
	"states":         {route: "states", page: listStateMachines},
}

// resourceDetails names the service of each read of a single resource.
var resourceDetails = map[string]string{
	logEventsList: "logs", stackEventsList: "cloudformation", stackResourcesList: "cloudformation", stackOutputsList: "cloudformation",
}

// keeps reports whether the AWS Emulator keeps the listed resources.
func (r *ServiceRoutes) keeps(l resourceListing) bool {
	if r == nil || r.emulator == nil {
		return false
	}
	return r.delegated(l.route) || l.route == buildProjectGroup && (r.external[l.route] || r.delegated("codebuild"))
}

// EmulatorResources names the services whose resources the AWS Emulator keeps.
// The value is "all", or "part" when Tenka still owns the rest of the service.
func (r *ServiceRoutes) EmulatorResources() map[string]string {
	services := map[string]string{}
	for service, listing := range resourceListings {
		if !r.keeps(listing) {
			continue
		}
		services[service] = "all"
		if !r.delegated(service) {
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
	owner, detail := resourceDetails[service]
	listing, ok := resourceListings[cmp.Or(owner, service)]
	query, unreadable := url.ParseQuery(req.URL.RawQuery)
	region := query.Get("region")
	switch {
	case !ok:
		resourceError(w, http.StatusNotFound, "Resources of this service cannot be listed.")
		return
	case unreadable != nil || len(query["region"]) != 1 || !slices.Contains(Regions, region):
		resourceError(w, http.StatusBadRequest, "Name one Region of the simulator.")
		return
	case !r.keeps(listing):
		resourceError(w, http.StatusConflict, "The AWS Emulator does not own this service.")
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), resourceDeadline)
	defer cancel()
	switch {
	case service == logEventsList:
		r.serveLogEvents(ctx, w, region, query)
		return
	case detail:
		r.serveStack(ctx, w, service, region, query)
		return
	}
	signed := region
	if listing.global {
		signed = "us-east-1"
	}
	items, truncated, err := r.readList(ctx, service, region, signed)
	switch {
	case errors.Is(err, errInUse):
		resourceError(w, http.StatusServiceUnavailable, "Another request is using these resources. Try again later.")
	case err != nil:
		resourceError(w, http.StatusBadGateway, resourceFailure(err))
	default:
		resourceAnswer(w, http.StatusOK, map[string]any{"Service": service, "Region": region, "Items": items, "Truncated": truncated})
	}
}

// readList reads the whole list before the caller answers, so that a console
// that reads slowly never holds up a change.
func (r *ServiceRoutes) readList(ctx context.Context, service, region, signed string) ([]resourceItem, bool, error) {
	composite := service == "cloudformation" && r.stacks != nil
	// A call that changes a composite stack or a user pool holds its lock to its end.
	var changes *gate
	switch {
	case composite:
		changes = &r.stacks.mu
	case service == "cognito-idp":
		changes = &r.emulator.pools
	}
	if changes != nil {
		release, err := changes.read(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, false, errInUse // Nothing else means that somebody has the lock.
		}
		if err != nil {
			return nil, false, err
		}
		defer release()
	}
	items, truncated, err := resourceListings[service].read(region, func(call resourceCall, answer any) error {
		return r.emulator.readResources(ctx, signed, call, answer)
	})
	if err == nil && composite {
		r.stacks.withhold(region, items)
	}
	if err == nil {
		err = ctx.Err() // The last answer can take longer to read than to arrive.
	}
	return items, truncated, err
}

// withhold replaces the status of each stack of which Tenka still has to make
// or remove a part. The AWS Emulator knows only its own part, and would report
// that one as complete. A create with a lost result left no ID, so only its
// name can say which stack it may be. The caller holds rs.mu.
func (rs *routedStacks) withhold(region string, stacks []resourceItem) {
	for _, stack := range stacks {
		if rs.unfinished(region, stack["id"], stack["name"]) != nil {
			stack["status"] = "INCOMPLETE"
		}
	}
}

// unfinished returns the plan of a stack that Tenka has not made whole, or nil. A
// stack without an ID is found by its name.
func (rs *routedStacks) unfinished(region string, id, name any) *routedPlan {
	for _, p := range rs.plans {
		if p.region == region && (id != "" && id == p.id || (id == "" || p.id == "") && name == p.name) && !p.complete() {
			return p
		}
	}
	return nil
}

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

// read follows the pages up to the display limit and describes no resource
// beyond it. It reports truncated if it leaves a resource or a candidate
// unread. A page token that comes back would never end the list.
func (l resourceListing) read(region string, read resourceReader) (items []resourceItem, truncated bool, err error) {
	items = []resourceItem{}
	seen, names := map[[sha256.Size]byte]bool{}, map[any]bool{}
	for token := ""; ; {
		page, next, err := l.page(read, token)
		if err != nil {
			return nil, false, err
		}
		if slices.ContainsFunc(page, resourceItem.nameless) {
			return nil, false, errors.New("the AWS Emulator listed a resource without its name")
		}
		digest := sha256.Sum256([]byte(next))
		if next != "" && seen[digest] {
			return nil, false, errors.New("the AWS Emulator repeated a page token")
		}
		seen[digest] = true
		for len(page) != 0 && len(items) < resourceItemLimit {
			// A page that needs no description is filtered as a whole, so that
			// a row of another Region never counts as one left out.
			part := page
			if l.describe != nil {
				part = page[:min(len(page), resourceItemLimit-len(items), buildBatchLimit)]
			}
			page = page[len(part):]
			if l.describe != nil {
				if part, err = l.describe(read, part); err != nil {
					return nil, false, err
				}
			}
			for _, item := range part {
				home, identified := item[homeKey].(string)
				delete(item, homeKey)
				if identified && (home == "" || home != region && !l.everyRegion) {
					return nil, false, errors.New("the AWS Emulator listed a resource with the identity of another one")
				}
				if l.uniqueName && names[item["name"]] {
					return nil, false, errors.New("the AWS Emulator listed two resources with the same name")
				}
				names[item["name"]] = true
				if !identified || home == region {
					items = append(items, item)
				}
			}
		}
		if len(items) >= resourceItemLimit {
			truncated = len(items) > resourceItemLimit || len(page) != 0 || next != ""
			return items[:resourceItemLimit], truncated, nil
		}
		if next == "" {
			return items, false, nil
		}
		token = next
	}
}

var (
	regionName  = regexp.MustCompile(`^[a-z]+(-[a-z]+)+-[0-9]+$`)
	userPoolID  = regexp.MustCompile(`^([a-z]+(?:-[a-z]+)+-[0-9]+)_[A-Za-z0-9]+$`)
	stackUnique = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

	// The names that AWS documents for each kind of resource in an ARN. With
	// any other name, the ARN could be the one of a version or a part.
	arnNames = map[string]*regexp.Regexp{
		"stack/":        stackCreateName,
		"project/":      regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`),
		"stateMachine:": regexp.MustCompile("^[^\\s\\x00-\\x1f\\x7f-\\x{9f}\\x{fffe}\\x{ffff}\\x{10ffff}<>{}\\[\\]?*\"#%\\\\^|~`$&,;:/]+$"),
		"log-group:":    regexp.MustCompile(`^[A-Za-z0-9._/#-]+$`),
	}
)

// partitionOf returns the partition of a Region.
func partitionOf(region string) string {
	for _, partition := range [][2]string{
		{"cn-", "aws-cn"}, {"us-gov-", "aws-us-gov"}, {"eusc-", "aws-eusc"},
		{"us-iso-", "aws-iso"}, {"us-isob-", "aws-iso-b"}, {"eu-isoe-", "aws-iso-e"}, {"us-isof-", "aws-iso-f"},
	} {
		if strings.HasPrefix(region, partition[0]) {
			return partition[1]
		}
	}
	return "aws"
}

// poolRegion returns the Region that the ID of a user pool begins with.
func poolRegion(id string) string {
	if match := userPoolID.FindStringSubmatch(id); match != nil {
		return match[1]
	}
	return ""
}

// arnRegion returns the Region of the ARN of the named resource of a service.
func arnRegion(arn, service, kind, name string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[1] != partitionOf(parts[3]) || parts[2] != service ||
		!regionName.MatchString(parts[3]) || !stsAccount.MatchString(parts[4]) || parts[5] != kind+name || !arnNames[kind].MatchString(name) {
		return ""
	}
	return parts[3]
}

// stackRegion returns the Region of the ID of the named stack. The ID ends with
// a part that only CloudFormation knows.
func stackRegion(id, name string) string {
	cut := strings.LastIndexByte(id, '/')
	if cut < 0 || !stackUnique.MatchString(id[cut+1:]) {
		return ""
	}
	return arnRegion(id[:cut], "cloudformation", "stack/", name)
}

// nameless reports whether a part of the item's identity is empty.
func (i resourceItem) nameless() bool {
	return slices.ContainsFunc([]string{"name", "id", "arn"}, func(key string) bool { return i[key] == "" })
}

func epochTime(seconds float64) string {
	if seconds <= 0 {
		return ""
	}
	return time.UnixMilli(int64(math.Round(seconds * 1000))).UTC().Format(time.RFC3339Nano)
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

var (
	errInUse          = errors.New("another request uses these resources")
	errNoResourceList = errors.New("the AWS Emulator answered without a list")
	errOtherResource  = errors.New("the AWS Emulator did not describe the resources that it listed")
)

// readResources sends the call as the AWS Emulator's operator.
func (e *localEmulator) readResources(ctx context.Context, region string, call resourceCall, answer any) error {
	now := time.Now().UTC()
	signature := sdkSignature{service: call.service, region: region, date: now.Format("20060102"), headers: "x-amz-date"}
	signature.scope = signature.date + "/" + region + "/" + call.service + "/aws4_request"
	headers := http.Header{"X-Amz-Date": {now.Format("20060102T150405Z")}}
	method, path, query, body, decode := http.MethodPost, "/", "", []byte(nil), decodeXML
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
	response, err := e.sendAs(ctx, signer{e.key, e.secret, ""}, signature, method, path, query, headers, body)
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

// decodeXML reads one whole document. xml.Unmarshal alone ignores what follows
// the root, and a declaration in it.
func decodeXML(data []byte, answer any) error {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	for depth, roots := 0, 0; ; {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return xml.Unmarshal(data, answer)
		}
		if err != nil {
			return err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(token)) != 0 {
				return errNoResourceList
			}
		case xml.Directive:
			return errNoResourceList
		}
		if roots > 1 {
			return errNoResourceList
		}
	}
}

// strangers collects what is no row of an XML list. Without it, the decoder
// would leave out a row with an unknown name.
type strangers struct {
	Elements []struct{} `xml:",any"`
	Text     string     `xml:",chardata"`
}

func (s strangers) found() bool { return len(s.Elements) != 0 || strings.TrimSpace(s.Text) != "" }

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

func namedItems(names []string) []resourceItem {
	items := make([]resourceItem, len(names))
	for i, name := range names {
		items[i] = resourceItem{"name": name}
	}
	return items
}

func listStacks(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		Result struct {
			Stacks *struct {
				strangers
				Members []struct{ StackId, StackName, StackStatus, CreationTime, LastUpdatedTime, Description string } `xml:"member"`
			}
			Next string `xml:"NextToken"`
		} `xml:"DescribeStacksResult"`
	}
	if err := read(resourceCall{service: "cloudformation", operation: "DescribeStacks", parameters: pageToken("NextToken", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Result.Stacks == nil || answer.Result.Stacks.found() {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Result.Stacks.Members))
	for i, s := range answer.Result.Stacks.Members {
		items[i] = resourceItem{"name": s.StackName, "id": s.StackId, "status": s.StackStatus, "created": s.CreationTime, "modified": s.LastUpdatedTime, "description": s.Description,
			homeKey: stackRegion(s.StackId, s.StackName)}
	}
	return items, answer.Result.Next, nil
}

func listRoles(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		Result struct {
			Roles *struct {
				strangers
				Members []struct{ RoleName, Path, CreateDate, Description string } `xml:"member"`
			}
			More bool   `xml:"IsTruncated"`
			Next string `xml:"Marker"`
		} `xml:"ListRolesResult"`
	}
	if err := read(resourceCall{service: "iam", operation: "ListRoles", parameters: pageToken("Marker", token)}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Result.Roles == nil || answer.Result.Roles.found() {
		return nil, "", errNoResourceList
	}
	items := make([]resourceItem, len(answer.Result.Roles.Members))
	for i, r := range answer.Result.Roles.Members {
		items[i] = resourceItem{"name": r.RoleName, "path": r.Path, "created": r.CreateDate, "description": r.Description}
	}
	if !answer.Result.More {
		return items, "", nil
	}
	if answer.Result.Next == "" {
		return nil, "", errors.New("the AWS Emulator has more roles but named no next page")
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
			strangers
			Members []struct{ Name, CreationDate, BucketRegion string } `xml:"Bucket"`
		}
		Next string `xml:"ContinuationToken"`
	}
	if err := read(resourceCall{service: "s3", operation: "ListBuckets", path: "/", parameters: parameters}, &answer); err != nil {
		return nil, "", err
	}
	if answer.Buckets == nil || answer.Buckets.found() {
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
			MemorySize, Timeout                                           *int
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
		items[i] = resourceItem{"name": f.FunctionName, "package": f.PackageType, "runtime": f.Runtime, "memory": f.MemorySize, "timeout": f.Timeout, "modified": f.LastModified, "description": f.Description}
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
	return namedItems(names.TableNames), names.LastEvaluatedTableName, nil
}

func describeTables(read resourceReader, named []resourceItem) ([]resourceItem, error) {
	var items []resourceItem
	for _, table := range named {
		var answer struct {
			Table struct {
				TableName, TableStatus string
				CreationDateTime       float64
				ItemCount              *int64
				BillingModeSummary     struct{ BillingMode string }
				ProvisionedThroughput  struct{ ReadCapacityUnits int64 }
			}
		}
		err := read(resourceCall{service: "dynamodb", operation: "DescribeTable", input: map[string]any{"TableName": table["name"]}}, &answer)
		var failure resourceRefusal
		if errors.As(err, &failure) && failure.code == "ResourceNotFoundException" {
			continue // Deleted since ListTables.
		}
		if err != nil {
			return nil, err
		}
		if answer.Table.TableName != table["name"] {
			return nil, errOtherResource
		}
		billing := answer.Table.BillingModeSummary.BillingMode
		if billing == "" && answer.Table.ProvisionedThroughput.ReadCapacityUnits > 0 {
			billing = "PROVISIONED"
		}
		items = append(items, resourceItem{"name": table["name"], "status": answer.Table.TableStatus, "items": answer.Table.ItemCount, "billing": billing, "created": epochTime(answer.Table.CreationDateTime)})
	}
	return items, nil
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
		items[i] = resourceItem{homeKey: poolRegion(p.Id), "name": p.Name, "id": p.Id, "created": epochTime(p.CreationDate), "modified": epochTime(p.LastModifiedDate)}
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
	return namedItems(names.Projects), names.NextToken, nil
}

func describeBuildProjects(read resourceReader, named []resourceItem) ([]resourceItem, error) {
	names := make([]any, len(named))
	for i, project := range named {
		names[i] = project["name"]
	}
	var answer struct {
		Projects []struct {
			Arn, Name, Description string
			Source                 struct{ Type string }
			Environment            struct{ Image string }
			LastModified           float64
		}
		Missing []string `json:"projectsNotFound"`
	}
	if err := read(resourceCall{service: "codebuild", operation: "BatchGetProjects", input: map[string]any{"names": names}}, &answer); err != nil {
		return nil, err
	}
	if answer.Projects == nil {
		return nil, errNoResourceList
	}
	// Each name has one entry: a project, or a note that it was deleted since
	// ListProjects.
	if len(answer.Projects)+len(answer.Missing) != len(names) {
		return nil, errOtherResource
	}
	described := map[any]resourceItem{}
	for _, p := range answer.Projects {
		described[p.Name] = resourceItem{homeKey: arnRegion(p.Arn, "codebuild", "project/", p.Name), "name": p.Name, "source": p.Source.Type, "image": p.Environment.Image, "modified": epochTime(p.LastModified), "description": p.Description}
	}
	for _, name := range answer.Missing {
		described[name] = nil
	}
	var items []resourceItem
	for _, name := range names {
		project, ok := described[name]
		if !ok {
			return nil, errOtherResource
		}
		delete(described, name)
		if project != nil {
			items = append(items, project)
		}
	}
	return items, nil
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
		items[i] = resourceItem{homeKey: arnRegion(m.StateMachineArn, "states", "stateMachine:", m.Name), "name": m.Name, "type": m.Type, "created": epochTime(m.CreationDate), "arn": m.StateMachineArn}
	}
	return items, answer.NextToken, nil
}

func listLogGroups(read resourceReader, token string) ([]resourceItem, string, error) {
	var answer struct {
		LogGroups []struct {
			Arn, LogGroupArn, LogGroupName string
			RetentionInDays                int // CloudWatch Logs leaves it out if the events never expire.
			StoredBytes                    *int64
			CreationTime                   int64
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
		// The second ARN is the first one without the last part, or absent.
		arn, home := strings.TrimSuffix(g.Arn, ":*"), ""
		if g.LogGroupArn == "" || g.LogGroupArn == arn {
			home = arnRegion(arn, "logs", "log-group:", g.LogGroupName)
		}
		items[i] = resourceItem{homeKey: home, "name": g.LogGroupName, "retention": g.RetentionInDays, "bytes": g.StoredBytes, "created": epochTime(float64(g.CreationTime) / 1000)}
	}
	return items, answer.NextToken, nil
}
