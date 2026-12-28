package aws

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const testStack = "arn:aws:cloudformation:us-east-1:000000000000:stack/s/1"

// beforeTheOperation is older than each operation of the fake emulator.
var beforeTheOperation = time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)

// deploymentStage is an emulator with buckets, a role and a distribution.
type deploymentStage struct {
	*fakeEmulator
	channel *provisionChannel
	buckets map[string]map[string]string // bucket to key to content
	headers map[string]http.Header       // path to upload headers
	tags    map[string]string            // bucket to tag keys, with a space between two
	clock   time.Time                    // the time of the next uploads
	stored  map[string]time.Time         // path to the time of its upload
	granted []string                     // "<action> <resource pattern>"
	owner   string                       // the stack of the function
	role    string                       // the function's configuration
	batches []int
	paths   []string // escaped paths of the uploads
	started []string // paths of the invalidations
	pending int      // reads until an invalidation completes
	scaling []string // calls of Application Auto Scaling
	pages   string   // replaces the end of every list
	stamp   string   // replaces the time of every object in a list
}

// zipped returns an archive of the files, each with its name and its content.
func zipped(t *testing.T, files ...string) string {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for i := 0; i < len(files); i += 2 {
		file, err := writer.Create(files[i])
		if err == nil {
			_, err = file.Write([]byte(files[i+1]))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.String()
}

func newDeploymentStage(t *testing.T) *deploymentStage {
	t.Helper()
	archive := zipped(t, "index.html", "<<m>> index.html", "assets/a b+@.js", "<<m>> assets/a b+@.js")
	s := &deploymentStage{fakeEmulator: newFakeEmulator(t), headers: map[string]http.Header{}, tags: map[string]string{}, clock: beforeTheOperation, stored: map[string]time.Time{}, pending: 1, owner: testStack, role: `{"Role":"arn:aws:iam::000000000000:role/deploy"}`,
		buckets: map[string]map[string]string{"src": {"site.zip": archive}, "dst": {"web/old.txt": "old", "other.txt": "kept"}, "former": {"web/a": "a", "b": "b"}},
		granted: []string{"s3:GetObject arn:aws:s3:::src/*", "s3:PutObject arn:aws:s3:::dst/*", "s3:DeleteObject arn:aws:s3:::dst/*", "s3:DeleteObject arn:aws:s3:::former/*", "s3:ListBucket arn:aws:s3:::dst",
			"s3:ListBucket arn:aws:s3:::former", "s3:GetBucketTagging arn:aws:s3:::dst", "s3:GetBucketTagging arn:aws:s3:::former", "cloudfront:CreateInvalidation arn:aws:cloudfront::000000000000:distribution/E1", "cloudfront:GetInvalidation arn:aws:cloudfront::000000000000:distribution/E1"}}
	s.more = s.serve
	s.roles["deploy"] = fakeRole{arn: "arn:aws:iam::000000000000:role/deploy", id: "AROADEPLOY000001", allowed: func(action, resource string, _ map[string]string) bool {
		return slices.ContainsFunc(s.granted, func(grant string) bool {
			granted, pattern, _ := strings.Cut(grant, " ")
			prefix, wild := strings.CutSuffix(pattern, "*")
			return action == granted && (resource == pattern || wild && strings.HasPrefix(resource, prefix))
		})
	}}
	s.channel = provisioningRoutes(t, s.fakeEmulator).provisioner.channel
	s.channel.patience = time.Second
	return s
}

func (s *deploymentStage) serve(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
	switch {
	case operation == "SimulatePrincipalPolicy":
		count := 0
		for form.Has(fmt.Sprintf("ResourceArns.member.%d", count+1)) {
			count++
		}
		s.batches = append(s.batches, count)
		return false
	case operation == "GET /2015-03-31/functions/deployer":
		fmt.Fprintf(w, `{"Configuration":%s,"Tags":{"aws:cloudformation:stack-id":%q}}`, s.role, s.owner)
	case operation == "POST /2020-05-31/distribution/E1/invalidation":
		s.started = append(s.started, string(body))
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, "<Invalidation><Id>I1</Id><Status>InProgress</Status></Invalidation>")
	case operation == "GET /2020-05-31/distribution/E1/invalidation/I1":
		status := "InProgress"
		if s.pending--; s.pending <= 0 {
			status = "Completed"
		}
		fmt.Fprintf(w, "<Invalidation><Id>I1</Id><Status>%s</Status></Invalidation>", status)
	case strings.HasPrefix(r.Header.Get("X-Amz-Target"), "AnyScaleFrontendService."):
		if operation != "ListTagsForResource" {
			s.scaling = append(s.scaling, operation+" "+string(body))
		}
		if !s.tagging(w, operation, body) {
			fmt.Fprint(w, `{"ScalableTargets":[{"ScalableTargetARN":"arn:target"}]}`)
		}
	default:
		bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		objects, ok := s.buckets[bucket]
		if !ok {
			return false
		}
		s.serveObject(w, r, bucket, key, objects, body)
	}
	return true
}

func (s *deploymentStage) serveObject(w http.ResponseWriter, r *http.Request, bucket, key string, objects map[string]string, body []byte) {
	query := r.URL.Query()
	content, found := objects[key]
	switch {
	case r.Method == http.MethodPut:
		objects[key], s.stored[r.URL.Path] = string(body), s.clock
		s.headers[r.URL.Path] = r.Header
		s.paths = append(s.paths, r.RequestURI)
		w.Header().Set("X-Amz-Version-Id", "v-"+path.Base(key))
	case r.Method == http.MethodDelete:
		delete(objects, key)
		w.WriteHeader(http.StatusNoContent)
	case query.Has("tagging"):
		if s.tags[bucket] == "" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, "<Tagging><TagSet><Tag><Key>x</Key></Tag>")
		for _, tag := range strings.Fields(s.tags[bucket]) {
			fmt.Fprintf(w, "<Tag><Key>%s</Key></Tag>", tag)
		}
		fmt.Fprint(w, "</TagSet></Tagging>")
	case query.Get("list-type") == "2":
		// Each page holds one key.
		keys := slices.DeleteFunc(slices.Sorted(maps.Keys(objects)), func(key string) bool {
			return !strings.HasPrefix(key, query.Get("prefix")) || key <= query.Get("continuation-token")
		})
		fmt.Fprint(w, "<ListBucketResult>")
		if len(keys) != 0 {
			stored, known := s.stored["/"+bucket+"/"+keys[0]]
			if !known {
				stored = beforeTheOperation
			}
			stamp := cmp.Or(s.stamp, stored.UTC().Format("2006-01-02T15:04:05")+".000Z")
			fmt.Fprintf(w, "<Contents><Key>%s</Key><LastModified>%s</LastModified><Size>%d</Size></Contents>", xmlText(keys[0]), stamp, len(objects[keys[0]]))
		}
		if s.pages != "" {
			fmt.Fprint(w, strings.ReplaceAll(s.pages, "NEXT", query.Get("continuation-token")+"n"))
		} else if len(keys) > 1 {
			fmt.Fprintf(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken>", xmlText(keys[0]))
		}
		fmt.Fprint(w, "</ListBucketResult>")
	case !found:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodHead:
		w.Header().Set("X-Amz-Version-Id", "old-"+path.Base(key))
	default:
		fmt.Fprint(w, content)
	}
}

// instead answers the requests that match operation before the stage does.
// serve reports whether it answered.
func (s *deploymentStage) instead(operation string, serve func(w http.ResponseWriter, r *http.Request) bool) {
	next := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, asked string, form url.Values, body []byte) bool {
		return asked == operation && serve(w, r) || next(w, r, asked, form, body)
	}
}

// revoke takes an action away from the role.
func (s *deploymentStage) revoke(action string) {
	s.granted = slices.DeleteFunc(s.granted, func(grant string) bool { return strings.HasPrefix(grant, action+" ") })
}

// ask sends one custom resource request and returns the answer.
func (s *deploymentStage) ask(t *testing.T, kind string, properties, old map[string]any) customResponse {
	t.Helper()
	request := map[string]any{"RequestType": kind, "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "Deploy",
		"ResourceType": provision.DeploymentType, "ResourceProperties": properties, "OldResourceProperties": old}
	switch kind {
	case "Update":
		request["PhysicalResourceId"] = createdAs(t, old)
	case "Delete":
		request["PhysicalResourceId"] = createdAs(t, properties)
	}
	return s.send(t, request)
}

// createdAs is the physical ID of a deployment whose creation wrote its files.
func createdAs(t *testing.T, properties map[string]any) string {
	d, _ := provision.ParseBucketDeployment(propertiesOf(t, properties))
	return writtenID("r0", d)
}

// remove sends the deletion of the resource that an earlier answer named.
func (s *deploymentStage) remove(t *testing.T, physical string, properties map[string]any) customResponse {
	t.Helper()
	return s.send(t, map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r2", "LogicalResourceId": "Deploy",
		"PhysicalResourceId": physical, "ResourceType": provision.DeploymentType, "ResourceProperties": properties})
}

// restart replaces the simulator. The emulator stays.
func (s *deploymentStage) restart(t *testing.T) {
	t.Helper()
	s.channel.close()
	s.channel = provisioningRoutes(t, s.fakeEmulator).provisioner.channel
	s.channel.patience = time.Second
}

func (s *deploymentStage) send(t *testing.T, request map[string]any) customResponse {
	t.Helper()
	message, err := json.Marshal(sealed(request))
	if err != nil {
		t.Fatal(err)
	}
	defer s.channel.forget(message)
	s.answers = nil
	if err := s.channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil || len(s.answers) != 1 {
		t.Fatalf("%v %v", err, s.answers)
	}
	return s.answers[0]
}

// forget makes the channel take the same message as a new request.
func (c *provisionChannel) forget(message []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.requests, sha256.Sum256(message))
}

func listed(kind, status, physical string) string {
	return fmt.Sprintf("<PhysicalResourceId>%s</PhysicalResourceId><ResourceType>%s</ResourceType><ResourceStatus>%s</ResourceStatus>", physical, kind, status)
}

func (s *deploymentStage) during(status string) {
	s.resources = map[string]string{"Fn": listed("AWS::Lambda::Function", "CREATE_COMPLETE", "deployer"), "Deploy": listed(provision.DeploymentType, status, "")}
}

func deploymentProperties(change ...any) map[string]any {
	properties := map[string]any{"SourceBucketNames": []string{"src"}, "SourceObjectKeys": []string{"site.zip"}, "SourceMarkers": []any{map[string]string{"<<m>>": "value"}},
		"DestinationBucketName": "dst", "DestinationBucketKeyPrefix": "web", "DistributionId": "E1", "TenkaFunction": map[string]string{"LogicalId": "Fn", "Name": "deployer"}}
	for i := 0; i < len(change); i += 2 {
		if properties[change[i].(string)] = change[i+1]; change[i+1] == nil {
			delete(properties, change[i].(string))
		}
	}
	return properties
}

func propertiesOf(t *testing.T, properties map[string]any) []byte {
	data, err := json.Marshal(properties)
	if err != nil {
		t.Error(err)
	}
	return data
}

func TestBucketDeploymentCopiesTheFiles(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	got := s.ask(t, "Create", deploymentProperties("SystemMetadata", map[string]string{"cache-control": "no-cache"}, "UserMetadata", map[string]string{"team": "web  team"}, "DestinationBucketArn", "arn"), nil)
	if got.Status != "SUCCESS" || !strings.HasPrefix(got.PhysicalResourceId, "aws.cdk.s3deployment.r1.") || !reflect.DeepEqual(got.Data, map[string]any{"SourceObjectKeys": []any{"site.zip"}, "DestinationBucketArn": "arn"}) {
		t.Fatalf("%+v", got)
	}
	want := map[string]string{"web/index.html": "value index.html", "web/assets/a b+@.js": "value assets/a b+@.js", "other.txt": "kept"}
	if !maps.Equal(s.buckets["dst"], want) {
		t.Errorf("objects %q", s.buckets["dst"])
	}
	if !slices.Contains(s.paths, "/dst/web/assets/a%20b%2B%40.js") {
		t.Errorf("paths %q", s.paths)
	}
	headers := s.headers["/dst/web/assets/a b+@.js"]
	if headers.Get("Content-Type") != "text/javascript" || headers.Get("Cache-Control") != "no-cache" || headers.Get("X-Amz-Meta-Team") != "web  team" || !strings.Contains(headers.Get("Authorization"), "cache-control;content-type;") {
		t.Errorf("headers %v", headers)
	}
	if len(s.started) != 1 || !strings.Contains(s.started[0], "<Quantity>1</Quantity><Items><Path>/web/*</Path></Items>") || s.called("GET /2020-05-31/distribution/E1/invalidation/I1") != 1 {
		t.Errorf("invalidations %q", s.started)
	}

	s.during("UPDATE_IN_PROGRESS")
	former := deploymentProperties("DestinationBucketName", "former")
	got = s.ask(t, "Update", deploymentProperties("Extract", "false", "Prune", "false", "OutputObjectKeys", "false", "OutputObjectVersionIds", "true", "WaitForDistributionInvalidation", "false", "RetainOnDelete", "false"), former)
	if got.Status != "SUCCESS" || got.PhysicalResourceId != createdAs(t, former) || !reflect.DeepEqual(got.Data, map[string]any{"SourceObjectKeys": []any{}, "SourceObjectVersionIds": []any{"v-site.zip"}}) {
		t.Fatalf("%+v", got)
	}
	if len(s.buckets["dst"]) != 4 || !maps.Equal(s.buckets["former"], map[string]string{"b": "b"}) || len(s.started) != 2 || s.called("GET /2020-05-31/distribution/E1/invalidation/I1") != 1 {
		t.Errorf("after the update: %q %q", slices.Collect(maps.Keys(s.buckets["dst"])), s.buckets["former"])
	}
	if got = s.ask(t, "Update", deploymentProperties("DistributionId", nil, "Prune", "false"), nil); got.Status != "SUCCESS" || len(s.started) != 2 {
		t.Errorf("without a distribution: %+v %q", got, s.started)
	}
	s.granted = append(s.granted, "s3:PutObjectAcl arn:aws:s3:::dst/*")
	if got = s.ask(t, "Update", deploymentProperties("SystemMetadata", map[string]string{"acl": "private"}, "Prune", "false"), nil); got.Status != "SUCCESS" || s.headers["/dst/web/index.html"].Get("X-Amz-Acl") != "private" {
		t.Errorf("access control: %+v", got)
	}
	// The same destination is not emptied first.
	s.granted = slices.DeleteFunc(s.granted, func(grant string) bool {
		return strings.HasPrefix(grant, "s3:DeleteObject") || strings.HasPrefix(grant, "s3:ListBucket")
	})
	if got = s.ask(t, "Update", deploymentProperties("Prune", "false", "RetainOnDelete", "false"), deploymentProperties()); got.Status != "SUCCESS" {
		t.Errorf("%+v", got)
	}
}

// The stack waits for an answer, so one that ran out of time must send it.
func TestADeploymentThatTakesTooLongFailsTheStack(t *testing.T) {
	for deadline, properties := range map[time.Duration]map[string]any{
		time.Second:        deploymentProperties(),
		deploymentDeadline: deploymentProperties("ServiceTimeout", "1"),
	} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.channel.deadline, s.pending = deadline, 1000
		if got := s.ask(t, "Create", properties, nil); got.Status != "FAILED" || !strings.Contains(got.Reason, "did not finish in time") {
			t.Errorf("%s: %+v", deadline, got)
		}
	}
	for properties, want := range map[string]time.Duration{
		`{"ServiceTimeout":"90"}`: 90 * time.Second, `{"ServiceTimeout":90}`: 90 * time.Second, `{}`: time.Hour,
		`{"ServiceTimeout":"0"}`: time.Hour, `{"ServiceTimeout":"3601"}`: time.Hour, `{"ServiceTimeout":"x"}`: time.Hour, ``: time.Hour,
	} {
		if got := (customRequest{ResourceProperties: []byte(properties)}).timeout(); got != want {
			t.Errorf("%s: %s, want %s", properties, got, want)
		}
	}
	s := newDeploymentStage(t)
	// After a stop, the next process answers.
	s.answers = nil
	stopped, stop := context.WithCancel(t.Context())
	stop()
	message := fmt.Sprintf(`{"RequestType":"Delete","ResponseURL":"https://%s/answer","StackId":%q,"ResourceType":%q,"PhysicalResourceId":"p"}`, s.server.Listener.Addr(), testStack, provision.TagsType)
	if err := s.channel.answer(stopped, "us-east-1", time.Now(), []byte(message)); err == nil || len(s.answers) != 0 {
		t.Errorf("%v %v", err, s.answers)
	}
}

func TestBucketDeploymentDelete(t *testing.T) {
	for name, test := range map[string]struct {
		retain any
		tag    string
		kept   int
	}{
		"kept by default":   {nil, "", 2},
		"deleted":           {"false", "", 1},
		"another owner":     {"false", "aws-cdk:cr-owned:web:1a2b", 2},
		"owner of a prefix": {"false", "aws-cdk:cr-owned:docs:1a2b", 1},
		"owner of /web":     {"false", "aws-cdk:cr-owned:/web:1a2b", 1},
	} {
		s := newDeploymentStage(t)
		s.during("DELETE_IN_PROGRESS")
		s.tags["dst"] = test.tag
		got := s.ask(t, "Delete", deploymentProperties("RetainOnDelete", test.retain), nil)
		if got.Status != "SUCCESS" || got.PhysicalResourceId != createdAs(t, deploymentProperties()) || len(s.buckets["dst"]) != test.kept || s.buckets["dst"]["other.txt"] == "" || len(s.started) != 1 {
			t.Errorf("%s: %+v %q", name, got, s.buckets["dst"])
		}
	}
}

// A slash at the start of a prefix is a part of the keys. The function treats
// only a prefix of one slash as none, and only in the new properties.
func TestAPrefixWithALeadingSlashIsAnotherPrefix(t *testing.T) {
	objects := map[string]string{"web/old": "1", "/web/old": "2", "/x": "3", "y": "4"}
	const retained = "false"
	for name, test := range map[string]struct {
		kind, prefix, old, tag string
		kept                   []string
	}{
		"create in /web":         {"Create", "/web", "", "", []string{"/web/assets/a b+@.js", "/web/index.html", "/x", "web/old", "y"}},
		"create in web":          {"Create", "web", "", "", []string{"/web/old", "/x", "web/assets/a b+@.js", "web/index.html", "y"}},
		"create in /":            {"Create", "/", "", "", []string{"assets/a b+@.js", "index.html"}},
		"delete /web":            {"Delete", "/web", "", "", []string{"/x", "web/old", "y"}},
		"delete web":             {"Delete", "web", "", "", []string{"/web/old", "/x", "y"}},
		"delete an owned /web":   {"Delete", "/web", "", "aws-cdk:cr-owned:/web:1a2b", []string{"/web/old", "/x", "web/old", "y"}},
		"delete /, owned by /":   {"Delete", "/", "", "aws-cdk:cr-owned:/:1a2b", []string{"/web/old", "/x", "web/old", "y"}},
		"move from /web to docs": {"Update", "docs", "/web", "", []string{"/x", "docs/assets/a b+@.js", "docs/index.html", "web/old", "y"}},
		// The function would remove the keys below a slash. The deployment wrote none.
		"move from / to docs":   {"Update", "docs", "/", "", []string{"/web/old", "/x", "docs/assets/a b+@.js", "docs/index.html", "web/old", "y"}},
		"move from web to /web": {"Update", "/web", "web", "", []string{"/web/assets/a b+@.js", "/web/index.html", "/x", "y"}},
		"stay in web":           {"Update", "web", "web", "", []string{"/web/old", "/x", "web/assets/a b+@.js", "web/index.html", "y"}},
	} {
		s := newDeploymentStage(t)
		s.during(strings.ToUpper(test.kind) + "_IN_PROGRESS")
		s.buckets["dst"], s.tags["dst"] = maps.Clone(objects), test.tag
		got := s.ask(t, test.kind, deploymentProperties("DestinationBucketKeyPrefix", test.prefix, "RetainOnDelete", retained), deploymentProperties("DestinationBucketKeyPrefix", test.old))
		if keys := slices.Sorted(maps.Keys(s.buckets["dst"])); got.Status != "SUCCESS" || !slices.Equal(keys, test.kept) {
			t.Errorf("%s: %q, %+v", name, keys, got)
		}
		if want := "<Path>/" + strings.Trim(test.prefix, "/") + "/*</Path>"; !strings.Contains(s.started[0], strings.Replace(want, "//", "/", 1)) {
			t.Errorf("%s: invalidated %s", name, s.started[0])
		}
	}
}

func TestPruningKeepsOnlyEmptyFolderMarkers(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.buckets["dst"] = map[string]string{"web/empty/": "", "web/data/": "bytes"}
	if got := s.ask(t, "Create", deploymentProperties(), nil); got.Status != "SUCCESS" || !slices.Equal(slices.Sorted(maps.Keys(s.buckets["dst"])), []string{"web/assets/a b+@.js", "web/empty/", "web/index.html"}) {
		t.Errorf("%+v %q", got, s.buckets["dst"])
	}
	s.during("DELETE_IN_PROGRESS")
	if got := s.ask(t, "Delete", deploymentProperties("RetainOnDelete", "false"), nil); got.Status != "SUCCESS" || len(s.buckets["dst"]) != 0 {
		t.Errorf("a deletion kept a folder: %+v %q", got, s.buckets["dst"])
	}
}

// Nothing is deleted if a list or the tags of a bucket cannot be trusted.
func TestAnswersThatDoNotFitDeleteNothing(t *testing.T) {
	const good = "<Contents><Key>web/old.txt</Key><Size>3</Size></Contents>"
	list := func(body string) string { return "<ListBucketResult>" + body + "</ListBucketResult>" }
	for name, test := range map[string]struct{ list, tags, reason string }{
		"another key":           {list(good + "<Contents><Key>other.txt</Key></Contents>"), "", "s3:ListBucket failed: DestinationBucketName: the list has an object outside the destination"},
		"a key like the prefix": {list(good + "<Contents><Key>website</Key></Contents>"), "", "outside the destination"},
		"no key":                {list(good + "<Contents><Size>1</Size></Contents>"), "", "outside the destination"},
		"an empty key":          {list(good + "<Contents><Key></Key></Contents>"), "", "outside the destination"},
		"another list":          {"<ListVersionsResult>" + good + "</ListVersionsResult>", "", incomplete},
		"tags of another root":  {"", "<Tags><TagSet></TagSet></Tags>", "s3:GetBucketTagging failed: DestinationBucketName: " + incomplete},
		"no set of tags":        {"", "<Tagging></Tagging>", incomplete},
		"a tag without a key":   {"", "<Tagging><TagSet><Tag><Value>v</Value></Tag></TagSet></Tagging>", incomplete},
		"no tags at all":        {"", "<Tagging><TagSet></TagSet></Tagging>", ""},
	} {
		for _, kind := range []string{"Create", "Update", "Delete"} {
			if test.tags != "" && kind != "Delete" {
				continue
			}
			s := newDeploymentStage(t)
			s.during(strings.ToUpper(kind) + "_IN_PROGRESS")
			s.instead("GET /dst/", func(w http.ResponseWriter, r *http.Request) bool {
				body := test.list
				if r.URL.Query().Has("tagging") {
					body = test.tags
				}
				if body != "" {
					fmt.Fprint(w, body)
				}
				return body != ""
			})
			properties := deploymentProperties("RetainOnDelete", "false")
			if kind == "Update" {
				properties["DestinationBucketKeyPrefix"], properties["Prune"] = "docs", "false"
			}
			got := s.ask(t, kind, properties, deploymentProperties())
			if test.reason == "" {
				if got.Status != "SUCCESS" || s.buckets["dst"]["web/old.txt"] != "" {
					t.Errorf("%s: %+v", name, got)
				}
			} else if got.Status != "FAILED" || !strings.HasSuffix(got.Reason, test.reason) || s.called("DELETE /dst/web/old.txt")+s.called("DELETE /dst/other.txt") != 0 {
				t.Errorf("%s of %s: %+v", kind, name, got)
			}
		}
	}
}

// Only a size of zero makes a key with a slash at the end a folder. A deletion
// removes folders too, so it needs no size.
func TestPruningNeedsTheSizeOfEveryObject(t *testing.T) {
	for _, size := range []string{"", "<Size></Size>", "<Size> </Size>", "<Size>-1</Size>", "<Size>x</Size>", "<Size>0x0</Size>"} {
		for _, kind := range []string{"Create", "Delete"} {
			s := newDeploymentStage(t)
			s.during(strings.ToUpper(kind) + "_IN_PROGRESS")
			s.buckets["dst"] = map[string]string{"web/data/": "bytes"}
			s.instead("GET /dst/", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Query().Has("tagging") {
					return false
				}
				fmt.Fprint(w, "<ListBucketResult><Contents><Key>web/data/</Key><LastModified>2025-01-01T00:00:00.000Z</LastModified>"+size+"</Contents></ListBucketResult>")
				return true
			})
			got := s.ask(t, kind, deploymentProperties("RetainOnDelete", "false"), nil)
			_, kept := s.buckets["dst"]["web/data/"]
			if kind == "Create" && (got.Status != "FAILED" || !strings.HasSuffix(got.Reason, "without a valid size") || !kept) || kind == "Delete" && (got.Status != "SUCCESS" || kept) {
				t.Errorf("%s with %q: %+v, kept %v", kind, size, got, kept)
			}
		}
	}
}

// The stack goes back to the files of the old place, so they stay until nothing
// but their removal can fail.
func TestAMoveThatFailsKeepsTheOldFiles(t *testing.T) {
	move := func(change ...any) map[string]any {
		return deploymentProperties(append([]any{"RetainOnDelete", "false"}, change...)...)
	}
	for name, test := range map[string]struct {
		properties map[string]any
		change     func(*deploymentStage)
		reason     string
		uploads    bool
	}{
		"a prefix":                        {move("DestinationBucketKeyPrefix", "web/./x"), nil, "DestinationBucketKeyPrefix: a key with a dot segment", false},
		"a prefix without files":          {move("DestinationBucketKeyPrefix", "../former", "Exclude", []string{"*"}), nil, "DestinationBucketKeyPrefix: a key with a dot segment", false},
		"a long key":                      {move("DestinationBucketKeyPrefix", strings.Repeat("p", provision.MaxKey-len("/index.html"))), nil, "longer than 1024 bytes", false},
		"the name of a header":            {move("UserMetadata", map[string]string{"bad key": "v"}), nil, "UserMetadata: a key is not a name that HTTP allows", false},
		"the value of a header":           {move("UserMetadata", map[string]string{"a": "b\nc"}), nil, "UserMetadata: a value has a character", false},
		"the value of a known header":     {move("SystemMetadata", map[string]string{"content-language": "日本"}), nil, "SystemMetadata: a value has a character", false},
		"unknown metadata":                {move("SystemMetadata", map[string]string{"x": "y"}), nil, "SystemMetadata: unsupported key", false},
		"a pattern":                       {move("Exclude", []string{"[z-a]"}), nil, "Exclude: unsupported pattern", false},
		"a pattern with a slash":          {move("Exclude", []string{"/*"}), nil, "Exclude: a pattern that starts with a slash", false},
		"a pattern in the prefix":         {move("DestinationBucketKeyPrefix", "v[1]", "Exclude", []string{"x"}), nil, "DestinationBucketKeyPrefix: a prefix with *, ? or [", false},
		"no path":                         {move("DistributionPaths", []string{}), nil, "DistributionPaths: the list is empty", false},
		"a source without a name":         {move("SourceObjectKeys", []string{"reports/"}, "Extract", "false"), nil, "SourceObjectKeys: a key that ends with a slash", false},
		"a source without a key":          {move("SourceObjectKeys", []string{""}, "Extract", "false"), nil, "SourceObjectKeys: a key is empty", false},
		"a source":                        {move("SourceObjectKeys", []string{"none.zip"}), nil, "SourceObjectKeys: HTTP 404", false},
		"a marker":                        {move("SourceMarkers", []any{map[string]any{"m": 1}}), nil, "SourceMarkers: ", false},
		"a distribution":                  {move("DistributionId", "E1/.."), nil, "DistributionId: invalid distribution ID", false},
		"a long result":                   {move("DestinationBucketArn", strings.Repeat("a", answerLimit)), nil, "4096 bytes", false},
		"no permission to upload":         {move(), func(s *deploymentStage) { s.revoke("s3:PutObject") }, "s3:PutObject failed: DestinationBucketName: the role", false},
		"a refused upload":                {move(), func(s *deploymentStage) { s.status["PUT /dst/web/index.html"] = http.StatusBadRequest }, "s3:PutObject failed: DestinationBucketName: HTTP 400", true},
		"a list that ends early":          {move(), func(s *deploymentStage) { s.status["GET /dst/"] = http.StatusInternalServerError }, "s3:ListBucket failed: DestinationBucketName: HTTP 500", true},
		"a result with many versions":     {move("OutputObjectKeys", "false", "OutputObjectVersionIds", "true", "SourceBucketNames", slices.Repeat([]string{"src"}, answerLimit/3), "SourceObjectKeys", slices.Repeat([]string{"site.zip"}, answerLimit/3)), nil, "4096 bytes", false},
		"no permission to read a version": {move("OutputObjectVersionIds", "true"), nil, "s3:GetObject failed: DestinationBucketName: the role", true},
		"a result with a long version": {move("OutputObjectVersionIds", "true", "Extract", "false"), func(s *deploymentStage) {
			s.instead("PUT /dst/web/site.zip", func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("X-Amz-Version-Id", strings.Repeat("v", answerLimit))
				return true
			})
		}, "4096 bytes", true},
		"no permission to invalidate":           {move(), func(s *deploymentStage) { s.revoke("cloudfront:CreateInvalidation") }, "cloudfront:CreateInvalidation failed: DistributionId: the role", true},
		"no permission to read an invalidation": {move(), func(s *deploymentStage) { s.revoke("cloudfront:GetInvalidation") }, "cloudfront:GetInvalidation failed: DistributionId: the role", true},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		if test.change != nil {
			test.change(s)
		}
		before := maps.Clone(s.buckets["dst"])
		got := s.ask(t, "Update", test.properties, deploymentProperties("DestinationBucketName", "former"))
		if got.Status != "FAILED" || !strings.Contains(got.Reason, test.reason) || len(s.buckets["former"]) != 2 || !test.uploads && !maps.Equal(s.buckets["dst"], before) {
			t.Errorf("%s: %+v, old place %q, new place %q", name, got, s.buckets["former"], s.buckets["dst"])
		}
	}
}

// One of the two places of a move can hold the other one. Then only Prune removes
// files, and an object with the name of a source can stay.
func TestAMoveBetweenOverlappingPlacesRemovesOnlyWhatPruneRemoves(t *testing.T) {
	objects := map[string]string{"other": "0", "web/b/old": "1", "web/b/site.zip": "2", "web/c": "3"}
	for name, test := range map[string]struct {
		from, to, prune string
		removed         []string
		version         string
	}{
		"to a folder above":            {"web/b", "web", "false", nil, ""},
		"to a folder above, pruned":    {"web/b", "web", "true", []string{"web/b/old", "web/b/site.zip", "web/c"}, ""},
		"to a folder below":            {"web", "web/b", "false", nil, "old-site.zip"},
		"to a folder below, pruned":    {"web", "web/b", "true", []string{"web/b/old", "web/b/site.zip"}, ""},
		"to the whole bucket":          {"web", "", "false", nil, ""},
		"from the whole bucket":        {"", "web", "false", nil, ""},
		"to the same place, as folder": {"web", "web/", "false", nil, ""},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		s.granted = append(s.granted, "s3:GetObject arn:aws:s3:::dst/*")
		s.buckets["dst"] = maps.Clone(objects)
		got := s.ask(t, "Update", deploymentProperties("DestinationBucketKeyPrefix", test.to, "RetainOnDelete", "false", "Prune", test.prune, "OutputObjectVersionIds", "true"), deploymentProperties("DestinationBucketKeyPrefix", test.from))
		var removed []string
		for _, key := range slices.Sorted(maps.Keys(objects)) {
			if _, kept := s.buckets["dst"][key]; !kept {
				removed = append(removed, key)
			}
		}
		if got.Status != "SUCCESS" || !slices.Equal(removed, test.removed) || s.buckets["dst"][path.Join(test.to, "index.html")] == "" || !reflect.DeepEqual(got.Data["SourceObjectVersionIds"], []any{test.version}) {
			t.Errorf("%s: %+v, removed %q", name, got, removed)
		}
	}
}

// publish runs the deployment of another resource and reports its end.
func (s *deploymentStage) publish(t *testing.T, properties map[string]any) <-chan struct{} {
	ended := make(chan struct{})
	request := customRequest{RequestType: "Create", StackId: testStack, RequestId: "other", LogicalResourceId: "Other", ResourceType: provision.DeploymentType,
		ResourceProperties: sealedProperties(t, provision.DeploymentType, "Other", properties), sent: time.Now()}
	go func() {
		defer close(ended)
		if body, err := s.channel.work(t.Context(), "us-east-1", request); err != nil || !strings.Contains(string(body), `"SUCCESS"`) {
			t.Errorf("the other deployment: %s %v", body, err)
		}
	}()
	return ended
}

// Two deployments can use one place, one after the other. The files belong to
// the one that stored files there last.
func TestAMoveKeepsThePlaceThatAnotherDeploymentTookOver(t *testing.T) {
	now := time.Now()
	for name, test := range map[string]struct {
		place, tag string
		clock      time.Time // of the other deployment
		kept       bool
	}{
		"its tag":                      {"web", "aws-cdk:cr-owned:web:1a2b", beforeTheOperation, true},
		"its new files, without a tag": {"web", "", now, true},
		"new files in a folder":        {"web/b", "", now, true},
		"the tag of a folder":          {"web/b", "aws-cdk:cr-owned:web/b:1a2b", beforeTheOperation, true},
		"another place":                {"docs", "aws-cdk:cr-owned:docs:1a2b", now, false},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		s.pending = 1 << 30
		var other <-chan struct{}
		s.instead("GET /2020-05-31/distribution/E1/invalidation/I1", func(http.ResponseWriter, *http.Request) bool {
			if other == nil {
				s.tags["dst"], s.clock = test.tag, test.clock
				other = s.publish(t, deploymentProperties("DestinationBucketKeyPrefix", test.place, "DistributionId", nil, "Prune", "false"))
			}
			select {
			case <-other:
				s.pending = 1
			default:
			}
			return false
		})
		got := s.ask(t, "Update", deploymentProperties("DestinationBucketKeyPrefix", "new", "RetainOnDelete", "false"), deploymentProperties())
		_, old := s.buckets["dst"]["web/old.txt"]
		if got.Status != "SUCCESS" || s.buckets["dst"][test.place+"/index.html"] == "" || s.buckets["dst"]["new/index.html"] == "" || old != test.kept {
			t.Errorf("%s: %+v, left %q", name, got, slices.Sorted(maps.Keys(s.buckets["dst"])))
		}
	}
}

// Whatever a deployment decided about a place holds until its last request.
func TestNobodyStoresFilesWhileAnotherDeploymentRemovesThem(t *testing.T) {
	for kind, properties := range map[string]map[string]any{
		"Create": deploymentProperties(), "Update": deploymentProperties("DestinationBucketKeyPrefix", "new", "RetainOnDelete", "false"), "Delete": deploymentProperties("RetainOnDelete", "false"),
	} {
		s := newDeploymentStage(t)
		s.during(strings.ToUpper(kind) + "_IN_PROGRESS")
		for i := range 3 * simulatedResources {
			s.buckets["dst"][fmt.Sprintf("web/%03d", i)] = "old"
		}
		var other <-chan struct{}
		s.instead("GET /dst/", func(_ http.ResponseWriter, r *http.Request) bool {
			if other == nil && r.URL.Query().Get("prefix") == "web/" {
				s.clock = time.Now()
				other = s.publish(t, deploymentProperties("DistributionId", nil, "Prune", "false", "SourceMarkers", nil))
			}
			return false
		})
		got := s.ask(t, kind, properties, deploymentProperties())
		if other == nil {
			t.Fatalf("%s: the old place was not listed", kind)
		}
		soon(t, "the other deployment", other)
		last := 0
		for i, call := range s.calls {
			if strings.Contains(call, "DELETE /dst/web/") {
				last = i
			}
		}
		stored := slices.IndexFunc(s.calls[last:], func(call string) bool { return strings.HasSuffix(call, "PUT /dst/web/index.html") })
		if got.Status != "SUCCESS" || last == 0 || stored < 0 || s.buckets["dst"]["web/index.html"] != "<<m>> index.html" || len(s.buckets["dst"]) > 5 {
			t.Errorf("%s: %+v, left %q", kind, got, slices.Sorted(maps.Keys(s.buckets["dst"])))
		}
	}
}

// CDK tags a bucket with the prefix of each deployment that uses it. A place is
// taken if a tag names it, a folder of it or a folder around it. The function
// also reads the tag of website as one of web. This keeps files that nobody else
// needs in some of these cases, on purpose.
func TestATagKeepsEveryPlaceThatItTouches(t *testing.T) {
	for name, test := range map[string]struct {
		from, to, tags string
		kept           bool
	}{
		"no tag":                              {"web", "docs", "", false},
		"the new place":                       {"web", "docs", "docs:1", false},
		"the old place":                       {"web", "docs", "docs:1 web:2", true},
		"the old place, before another one":   {"web", "docs", "docs:1 web:2 other:3", true},
		"a folder in it":                      {"web", "docs", "docs:1 web/b:2", true},
		"the folder around it":                {"web/b", "docs", "docs:1 web:2", true},
		"the whole bucket":                    {"web", "docs", "docs:1 2", true},
		"the whole bucket, as a slash":        {"web", "docs", "docs:1 /:2", true},
		"a place whose name begins like it":   {"web", "docs", "docs:1 website:2", true},
		"the new place, which begins like it": {"web", "web2", "web2:1", true},
		"a place with a slash at the start":   {"web", "docs", "docs:1 /web:2", false},
		"a place whose name begins its own":   {"website", "docs", "docs:1 web:2", false},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		old := path.Join(test.from, "z.txt")
		s.buckets["dst"] = map[string]string{old: "old"}
		for _, tag := range strings.Fields(test.tags) {
			s.tags["dst"] += " aws-cdk:cr-owned:" + tag
		}
		got := s.ask(t, "Update", deploymentProperties("DestinationBucketKeyPrefix", test.to, "RetainOnDelete", "false", "Prune", "false", "DistributionId", nil), deploymentProperties("DestinationBucketKeyPrefix", test.from))
		if _, kept := s.buckets["dst"][old]; got.Status != "SUCCESS" || kept != test.kept {
			t.Errorf("%s: %+v, left %q", name, got, slices.Sorted(maps.Keys(s.buckets["dst"])))
		}
	}
}

// A deployment stored its own files before the operation that ends it. So a newer
// file is one of somebody else.
func TestAPlaceWithNewerFilesIsKept(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 2, 5e8, time.UTC)
	for name, test := range map[string]struct {
		kind, state string
		stored      time.Time
		kept        bool
	}{
		"a move, before":             {"Update", "UPDATE_IN_PROGRESS", start.Add(-time.Second), false},
		"a move, in the same second": {"Update", "UPDATE_IN_PROGRESS", start.Truncate(time.Second), true},
		"a move, after":              {"Update", "UPDATE_IN_PROGRESS", start.Add(time.Hour), true},
		"a removed resource, before": {"Delete", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", start.Add(-time.Second), false},
		"a removed resource, after":  {"Delete", "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", start.Add(time.Hour), true},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		s.state, s.operations[0].start, s.stored["/dst/web/old.txt"] = test.state, start, test.stored
		properties := deploymentProperties("RetainOnDelete", "false", "DistributionId", nil)
		if test.kind == "Update" {
			properties["DestinationBucketKeyPrefix"] = "new"
		}
		got := s.ask(t, test.kind, properties, deploymentProperties())
		if _, kept := s.buckets["dst"]["web/old.txt"]; got.Status != "SUCCESS" || kept != test.kept {
			t.Errorf("%s: %+v, kept %v", name, got, kept)
		}
	}
	for _, stamp := range []string{" ", "today", "2026-01-01"} {
		for _, kind := range []string{"Update", "Delete"} {
			s := newDeploymentStage(t)
			s.during(strings.ToUpper(kind) + "_IN_PROGRESS")
			s.stamp = stamp
			properties := deploymentProperties("RetainOnDelete", "false", "Prune", "false", "DistributionId", nil)
			if kind == "Update" {
				properties["DestinationBucketKeyPrefix"] = "new"
			}
			if got := s.ask(t, kind, properties, deploymentProperties()); got.Status != "FAILED" || !strings.HasSuffix(got.Reason, "without a valid time") || s.buckets["dst"]["web/old.txt"] == "" {
				t.Errorf("%s with the time %q: %+v", kind, stamp, got)
			}
		}
	}
}

// A stack removes files only while it goes forward or while its owner deletes it.
// The log says why other files stay. It shows no property, because the value can
// come from a parameter that nobody may see.
func TestTheLogSaysWhyFilesStayAndShowsNoProperty(t *testing.T) {
	const from, near, away = secret, secret + "/b", "docs"
	const back = "the stack rolls back"
	const taken = "a tag of the bucket or a newer file shows that another deployment uses it"
	start := time.Date(2026, 1, 1, 0, 0, 2, 0, time.UTC)
	for name, test := range map[string]struct {
		state   string
		to      string // the new prefix of an update, or none for a deletion
		change  func(s *deploymentStage, request map[string]any)
		removed bool
		reason  string // or none if nothing is said
	}{
		"a move":                    {"UPDATE_IN_PROGRESS", away, nil, true, ""},
		"a removed resource":        {"UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "", nil, true, ""},
		"a deleted stack":           {"DELETE_IN_PROGRESS", "", nil, true, ""},
		"an update of one place":    {"UPDATE_IN_PROGRESS", from + "/", nil, false, ""},
		"its rollback":              {"UPDATE_ROLLBACK_IN_PROGRESS", from + "/", nil, false, ""},
		"the rollback of a stack":   {"ROLLBACK_IN_PROGRESS", "", nil, false, back},
		"the rollback of an update": {"UPDATE_ROLLBACK_COMPLETE_CLEANUP_IN_PROGRESS", "", nil, false, back},
		"the rollback of a move":    {"UPDATE_ROLLBACK_IN_PROGRESS", away, nil, false, back},
		"an overlapping move":       {"UPDATE_IN_PROGRESS", near, nil, false, "the new place overlaps it"},
		"a place that only an update filled": {"DELETE_IN_PROGRESS", "", func(_ *deploymentStage, request map[string]any) {
			request["PhysicalResourceId"] = writtenPrefix + "r0"
		}, false, "the creation of the deployment stored no file there"},
		"a failed creation": {"DELETE_IN_PROGRESS", "", func(_ *deploymentStage, request map[string]any) {
			request["PhysicalResourceId"] = "Deploy"
		}, false, "its creation failed"},
		"a tag":        {"UPDATE_IN_PROGRESS", away, func(s *deploymentStage, _ map[string]any) { s.tags[secret] = ownedBucketTag + ":" + from + ":1" }, false, taken},
		"a newer file": {"DELETE_IN_PROGRESS", "", func(s *deploymentStage, _ map[string]any) { s.stored["/"+secret+"/"+from+"/a"] = start }, false, taken},
		"files that are retained": {"DELETE_IN_PROGRESS", "", func(_ *deploymentStage, request map[string]any) {
			delete(request["ResourceProperties"].(map[string]any), "RetainOnDelete")
		}, false, ""},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		s.state, s.operations[0].start, s.buckets[secret] = test.state, start, map[string]string{from + "/a": "a"}
		for _, action := range []string{"s3:PutObject", "s3:DeleteObject", "s3:ListBucket", "s3:GetBucketTagging"} {
			s.granted = append(s.granted, action+" arn:aws:s3:::"+secret+"*")
		}
		at := func(prefix string) map[string]any {
			return deploymentProperties("DestinationBucketName", secret, "DestinationBucketKeyPrefix", prefix, "RetainOnDelete", "false", "Prune", "false", "DistributionId", nil)
		}
		request := map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "Deploy",
			"PhysicalResourceId": createdAs(t, at(from)), "ResourceType": provision.DeploymentType, "ResourceProperties": at(from)}
		if test.to != "" {
			request["RequestType"], request["ResourceProperties"], request["OldResourceProperties"] = "Update", at(test.to), at(from)
		}
		if test.change != nil {
			test.change(s, request)
		}
		want := ""
		if test.reason != "" {
			want = `The bucket deployment "Deploy" of the stack "` + testStack + `" removes no file from the place that it leaves, because ` + test.reason + ".\n"
		}
		var written bytes.Buffer
		log.SetOutput(&written)
		log.SetFlags(0)
		got := s.send(t, request)
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
		if _, kept := s.buckets[secret][from+"/a"]; got.Status != "SUCCESS" || kept == test.removed || written.String() != want {
			t.Errorf("%s: %+v, kept %v, the log has %q", name, got, kept, written.String())
		}
	}
}

// The stack takes a move back. Its own files are still at the old place, or it
// stores them again, so any other file there belongs to somebody else.
func TestTheRollbackOfAMoveRemovesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		old  map[string]any // the properties of the update that failed
		kept bool
	}{
		"from another prefix":               {deploymentProperties("DestinationBucketKeyPrefix", "new"), true},
		"from another bucket":               {deploymentProperties("DestinationBucketName", "former"), true},
		"from a folder of the place":        {deploymentProperties("DestinationBucketKeyPrefix", "web/b"), true},
		"from no valid place":               {deploymentProperties("DestinationBucketName", nil), true},
		"from the same place":               {deploymentProperties(), false},
		"from the same place, with a slash": {deploymentProperties("DestinationBucketKeyPrefix", "web/"), false},
	} {
		s := newDeploymentStage(t)
		s.during("UPDATE_IN_PROGRESS")
		s.state = "UPDATE_ROLLBACK_IN_PROGRESS"
		got := s.ask(t, "Update", deploymentProperties("RetainOnDelete", "false", "DistributionId", nil), test.old)
		if _, kept := s.buckets["dst"]["web/old.txt"]; got.Status != "SUCCESS" || kept != test.kept || s.buckets["dst"]["web/index.html"] == "" {
			t.Errorf("%s: %+v, left %q", name, got, slices.Sorted(maps.Keys(s.buckets["dst"])))
		}
	}
}

// A deployment without a file still ends with an invalidation, because an
// update can have stored files. They stay.
func TestADeploymentThatBeganWithoutFilesInvalidatesAtItsEnd(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	empty, full := deploymentProperties("Exclude", []string{"*"}, "RetainOnDelete", "false"), deploymentProperties("RetainOnDelete", "false")
	created := s.ask(t, "Create", empty, nil)
	if created.Status != "SUCCESS" || created.PhysicalResourceId != "aws.cdk.s3deployment.r1" || len(s.started) != 1 {
		t.Fatalf("a creation without a file: %+v, %d invalidations", created, len(s.started))
	}
	for i, old := range []map[string]any{empty, full} {
		got := s.send(t, map[string]any{"RequestType": "Update", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r2", "LogicalResourceId": "Deploy",
			"PhysicalResourceId": created.PhysicalResourceId, "ResourceType": provision.DeploymentType, "ResourceProperties": full, "OldResourceProperties": old})
		if got.Status != "SUCCESS" || got.PhysicalResourceId != created.PhysicalResourceId || len(s.started) != 2+i {
			t.Fatalf("an update: %+v, %d invalidations", got, len(s.started))
		}
	}
	s.restart(t)
	s.during("DELETE_IN_PROGRESS")
	if got := s.remove(t, created.PhysicalResourceId, full); got.Status != "SUCCESS" || got.PhysicalResourceId != created.PhysicalResourceId || len(s.started) != 4 || s.buckets["dst"]["web/index.html"] == "" {
		t.Errorf("the end: %+v, %d invalidations, left %q", got, len(s.started), slices.Sorted(maps.Keys(s.buckets["dst"])))
	}
	// A creation that failed has nothing to invalidate.
	s = newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.status["POST /2020-05-31/distribution/E1/invalidation"] = http.StatusInternalServerError
	failed := s.ask(t, "Create", empty, nil)
	clear(s.status)
	s.state = "ROLLBACK_IN_PROGRESS"
	if got := s.remove(t, failed.PhysicalResourceId, empty); failed.Status != "FAILED" || failed.PhysicalResourceId != "Deploy" || got.Status != "SUCCESS" || len(s.started) != 0 {
		t.Errorf("a failed creation: %+v, then %+v, %d invalidations", failed, got, len(s.started))
	}
}

// A new role can have the name of the one that the deployment began with.
func TestADeploymentEndsWithItsRole(t *testing.T) {
	for _, operation := range []string{"GET /src/site.zip", "PUT /dst/web/index.html", "GET /dst/"} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.instead(operation, func(http.ResponseWriter, *http.Request) bool {
			role := s.roles["deploy"]
			role.id = "AROADEPLOY000002"
			s.roles["deploy"] = role
			return false
		})
		got := s.ask(t, "Create", deploymentProperties(), nil)
		if got.Status != "FAILED" || !strings.HasSuffix(got.Reason, "the permissions of the role of the function cannot be read") || s.buckets["dst"]["web/old.txt"] == "" || operation == "GET /src/site.zip" && len(s.paths) != 0 {
			t.Errorf("a new role after %s: %+v, left %q", operation, got, slices.Sorted(maps.Keys(s.buckets["dst"])))
		}
	}
}

// Each request has the ID that the one before returned, as CloudFormation sends
// it. The AWS Emulator could not roll a stack back after an update that returned
// another ID, so files stay that only an update stored.
func TestTheIDOfADeploymentDecidesWhatItsEndRemoves(t *testing.T) {
	type step struct {
		state      string
		properties map[string]any
		fails      bool
	}
	at := func(bucket string, change ...any) map[string]any {
		return deploymentProperties(append([]any{"DestinationBucketName", bucket, "RetainOnDelete", "false", "DistributionId", nil}, change...)...)
	}
	const forward, back = "UPDATE_IN_PROGRESS", "UPDATE_ROLLBACK_IN_PROGRESS"
	nothing := []any{"Exclude", []string{"*"}, "Prune", "false"}
	site := []string{"web/assets/a b+@.js", "web/index.html"}
	for name, test := range map[string]struct {
		id          string // of a deployment that the function created
		steps       []step // the first one creates the deployment if it has no ID
		dst, former []string
	}{
		"files from the creation":        {"", []step{{"CREATE_IN_PROGRESS", at("dst"), false}, {forward, at("dst"), false}}, nil, []string{"web/a"}},
		"files from an update":           {"", []step{{"CREATE_IN_PROGRESS", at("dst", nothing...), false}, {forward, at("dst"), false}}, site, []string{"web/a"}},
		"no file at all":                 {"", []step{{"CREATE_IN_PROGRESS", at("dst", nothing...), false}}, []string{"web/old.txt"}, []string{"web/a"}},
		"a move":                         {"", []step{{"CREATE_IN_PROGRESS", at("former"), false}, {forward, at("dst"), false}}, site, nil},
		"a move and back":                {"", []step{{"CREATE_IN_PROGRESS", at("former"), false}, {forward, at("dst"), false}, {forward, at("former"), false}}, site, nil},
		"a move that failed":             {"", []step{{"CREATE_IN_PROGRESS", at("former"), false}, {forward, at("dst", "DistributionId", "E2"), true}, {back, at("former"), false}}, site, nil},
		"a creation inside an update":    {"", []step{{forward, at("dst"), false}}, nil, []string{"web/a"}},
		"a deployment from the function": {"aws.cdk.s3deployment.00000000-0000-0000-0000-000000000000", []step{{forward, at("dst"), false}}, site, []string{"web/a"}},
	} {
		s := newDeploymentStage(t)
		s.granted = append(s.granted, "s3:PutObject arn:aws:s3:::former/*", "s3:GetBucketTagging arn:aws:s3:::former")
		id, last := test.id, test.steps[0].properties
		request := func(state, kind string, properties map[string]any) customResponse {
			s.during(state)
			s.state = state
			message := map[string]any{"RequestType": kind, "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "Deploy",
				"PhysicalResourceId": id, "ResourceType": provision.DeploymentType, "ResourceProperties": properties}
			if kind == "Update" {
				message["OldResourceProperties"] = last
			}
			return s.send(t, message)
		}
		for i, step := range test.steps {
			kind := "Update"
			if id == "" {
				kind = "Create"
			}
			got := request(step.state, kind, step.properties)
			if (got.Status == "FAILED") != step.fails || kind == "Update" && got.PhysicalResourceId != id {
				t.Errorf("%s, step %d: %+v", name, i, got)
			}
			id, last = got.PhysicalResourceId, step.properties
		}
		got := request("DELETE_IN_PROGRESS", "Delete", last)
		below := func(bucket string) (keys []string) {
			for _, key := range slices.Sorted(maps.Keys(s.buckets[bucket])) {
				if strings.HasPrefix(key, "web/") {
					keys = append(keys, key)
				}
			}
			return keys
		}
		if got.Status != "SUCCESS" || !slices.Equal(below("dst"), test.dst) || !slices.Equal(below("former"), test.former) {
			t.Errorf("%s: %+v, left %q and %q", name, got, below("dst"), below("former"))
		}
	}
}

// CloudFormation deletes the resource that a failed creation names. Nobody can
// always tell what such a creation stored, so its end removes nothing, even if the
// owner deletes the stack.
func TestTheEndOfAFailedCreationRemovesNothing(t *testing.T) {
	fails := func(operations ...string) func(*deploymentStage) {
		return func(s *deploymentStage) {
			for _, operation := range operations {
				s.status[operation] = http.StatusInternalServerError
			}
		}
	}
	for name, test := range map[string]struct {
		more   []any
		change func(*deploymentStage) // during the creation
		sent   time.Duration
		stored bool
	}{
		"a missing source":         {[]any{"SourceObjectKeys", []string{"none.zip"}}, nil, 0, false},
		"a wrong option":           {[]any{"Prune", "maybe"}, nil, 0, false},
		"no destination":           {[]any{"DestinationBucketName", nil}, nil, 0, false},
		"no function":              {nil, fails("GET /2015-03-31/functions/deployer"), 0, false},
		"every upload refused":     {nil, fails("PUT /dst/web/index.html", "PUT /dst/web/assets/a b+@.js"), 0, false},
		"a message that came late": {nil, nil, 2 * time.Hour, false},
		"an upload whose answer got lost": {[]any{"Include", []string{"index.html"}, "Exclude", []string{"*"}}, func(s *deploymentStage) {
			s.instead("PUT /dst/web/index.html", func(w http.ResponseWriter, _ *http.Request) bool {
				s.buckets["dst"]["web/index.html"] = "stored"
				breakConnection(w)
				return true
			})
		}, 0, true},
		"a list after the uploads": {nil, fails("GET /dst/"), 0, true},
		"the last step":            {nil, fails("POST /2020-05-31/distribution/E1/invalidation"), 0, true},
	} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		if test.change != nil {
			test.change(s)
		}
		properties := deploymentProperties(append([]any{"RetainOnDelete", "false"}, test.more...)...)
		if err := s.channel.answer(t.Context(), "us-east-1", time.Now().Add(-test.sent), []byte(s.deployment(t, "r1", properties))); err != nil || len(s.answers) != 1 || s.answers[0].Status != "FAILED" || s.answers[0].PhysicalResourceId != "Deploy" {
			t.Fatalf("%s: %v %+v", name, err, s.answers)
		}
		clear(s.status)
		s.restart(t)
		s.state = "DELETE_IN_PROGRESS"
		before := maps.Clone(s.buckets["dst"])
		got := s.remove(t, "Deploy", properties)
		if got.Status != "SUCCESS" || got.PhysicalResourceId != "Deploy" || !maps.Equal(s.buckets["dst"], before) || (before["web/index.html"] != "") != test.stored {
			t.Errorf("%s: %+v, left %q of %q", name, got, s.buckets["dst"], before)
		}
	}
}

// A stack that undoes a move sends the properties of the failed update as the
// old ones, even if that update never reached its place.
func TestAMoveEmptiesThePlaceOfTheCreationAlsoAfterAMoveThatFailed(t *testing.T) {
	first, second := deploymentProperties("DestinationBucketName", "former", "RetainOnDelete", "false"), deploymentProperties("RetainOnDelete", "false")
	// A creation, a move that fails before its first upload, its rollback by
	// another process, and a move.
	s := newDeploymentStage(t)
	s.granted = append(s.granted, "s3:PutObject arn:aws:s3:::former/*")
	s.during("CREATE_IN_PROGRESS")
	id := s.ask(t, "Create", first, nil).PhysicalResourceId
	update := func(state string, properties, old map[string]any) customResponse {
		t.Helper()
		s.state = state
		return s.send(t, map[string]any{"RequestType": "Update", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r2", "LogicalResourceId": "Deploy", "PhysicalResourceId": id,
			"ResourceType": provision.DeploymentType, "ResourceProperties": properties, "OldResourceProperties": old})
	}
	broken := deploymentProperties("RetainOnDelete", "false", "SourceObjectKeys", []string{"none.zip"})
	if got := update("UPDATE_IN_PROGRESS", broken, first); got.Status != "FAILED" || got.PhysicalResourceId != id || s.buckets["former"]["web/index.html"] == "" {
		t.Fatalf("a broken move: %+v, old place %q", got, s.buckets["former"])
	}
	s.restart(t)
	if got := s.remove(t, id, broken); got.Status != "SUCCESS" || s.buckets["dst"]["web/old.txt"] == "" {
		t.Errorf("a deletion in place of the rollback: %+v, left %q", got, s.buckets["dst"])
	}
	if got := update("UPDATE_ROLLBACK_IN_PROGRESS", first, broken); got.Status != "SUCCESS" || s.buckets["dst"]["web/old.txt"] == "" || s.buckets["former"]["web/index.html"] == "" {
		t.Errorf("the rollback: %+v, left %q", got, s.buckets["dst"])
	}
	if got := update("UPDATE_IN_PROGRESS", second, first); got.Status != "SUCCESS" || !maps.Equal(s.buckets["former"], map[string]string{"b": "b"}) || s.buckets["dst"]["web/index.html"] == "" {
		t.Errorf("a move: %+v, old place %q", got, s.buckets["former"])
	}
}

func TestAnInvalidationIsTheOneThatWasCreated(t *testing.T) {
	answer := func(root, id, status string) string {
		return "<" + root + "><Id>" + id + "</Id><Status>" + status + "</Status></" + root + ">"
	}
	pending, done := answer("Invalidation", "I1", "InProgress"), answer("Invalidation", "I1", "Completed")
	for name, test := range map[string]struct {
		created string
		polled  []string
		wait    string
		reason  string
	}{
		"complete at once":          {done, nil, "true", ""},
		"complete later":            {pending, []string{pending, done}, "true", ""},
		"without a wait":            {pending, nil, "false", ""},
		"another one completes":     {pending, []string{answer("Invalidation", "I2", "Completed")}, "true", "cloudfront:GetInvalidation"},
		"no ID in a poll":           {pending, []string{answer("Invalidation", "", "Completed")}, "true", "cloudfront:GetInvalidation"},
		"another answer to a poll":  {pending, []string{answer("Distribution", "I1", "Completed")}, "true", "cloudfront:GetInvalidation"},
		"no status in a poll":       {pending, []string{answer("Invalidation", "I1", "")}, "true", "cloudfront:GetInvalidation"},
		"another answer":            {answer("Distribution", "I1", "Completed"), nil, "true", "cloudfront:CreateInvalidation"},
		"no ID":                     {answer("Invalidation", "", "Completed"), nil, "true", "cloudfront:CreateInvalidation"},
		"no status":                 {answer("Invalidation", "I1", ""), nil, "true", "cloudfront:CreateInvalidation"},
		"no status, without a wait": {answer("Invalidation", "I1", ""), nil, "false", "cloudfront:CreateInvalidation"},
		"an unknown status":         {answer("Invalidation", "I1", "Deployed"), nil, "false", "cloudfront:CreateInvalidation"},
	} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.instead("POST /2020-05-31/distribution/E1/invalidation", func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, test.created)
			return true
		})
		polls := 0
		s.instead("GET /2020-05-31/distribution/E1/invalidation/I1", func(w http.ResponseWriter, _ *http.Request) bool {
			if polls++; polls > len(test.polled) {
				t.Errorf("%s: read %d times", name, polls)
				return false
			}
			fmt.Fprint(w, test.polled[polls-1])
			return true
		})
		got := s.ask(t, "Create", deploymentProperties("WaitForDistributionInvalidation", test.wait), nil)
		if test.reason == "" && got.Status != "SUCCESS" || test.reason != "" && !strings.HasSuffix(got.Reason, test.reason+" failed: DistributionId: "+incomplete) || polls != len(test.polled) {
			t.Errorf("%s: %+v after %d polls", name, got, polls)
		}
	}
}

func TestBucketDeploymentStaysWithinTheRole(t *testing.T) {
	for missing, field := range map[string]string{"s3:GetObject": "SourceObjectKeys", "s3:PutObject": "DestinationBucketName", "s3:ListBucket": "DestinationBucketName", "s3:DeleteObject": "DestinationBucketName", "cloudfront:CreateInvalidation": "DistributionId", "cloudfront:GetInvalidation": "DistributionId"} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.revoke(missing)
		got := s.ask(t, "Create", deploymentProperties(), nil)
		if got.Status != "FAILED" || !strings.HasSuffix(got.Reason, missing+" failed: "+field+": the role of the function is not allowed to do this") || s.buckets["dst"]["web/old.txt"] == "" && !strings.HasPrefix(missing, "cloudfront:") {
			t.Errorf("without %s: %+v", missing, got)
		}
		if wrote := s.buckets["dst"]["web/index.html"] != ""; wrote != (missing != "s3:GetObject" && missing != "s3:PutObject") {
			t.Errorf("without %s: wrote %v", missing, wrote)
		}
		if (len(s.started) != 0) != (missing == "cloudfront:GetInvalidation") {
			t.Errorf("without %s: invalidated %v", missing, s.started)
		}
	}
	s := newDeploymentStage(t)
	s.during("DELETE_IN_PROGRESS")
	s.revoke("s3:GetBucketTagging")
	if got := s.ask(t, "Delete", deploymentProperties("RetainOnDelete", "false"), nil); got.Status != "FAILED" || len(s.buckets["dst"]) != 2 {
		t.Errorf("without tags: %+v", got)
	}
}

// A request that is never sent needs no permission.
func TestOnlyAPollNeedsToReadAnInvalidation(t *testing.T) {
	for name, wait := range map[string]string{"complete at once": "true", "without a wait": "false"} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.revoke("cloudfront:GetInvalidation")
		if name == "complete at once" {
			s.instead("POST /2020-05-31/distribution/E1/invalidation", func(w http.ResponseWriter, _ *http.Request) bool {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, "<Invalidation><Id>I1</Id><Status>Completed</Status></Invalidation>")
				return true
			})
		}
		if got := s.ask(t, "Create", deploymentProperties("WaitForDistributionInvalidation", wait), nil); got.Status != "SUCCESS" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The role can lose a permission while its deployment runs.
func TestARoleIsAskedBeforeEachRequest(t *testing.T) {
	refused := func(got customResponse, action string) bool {
		return got.Status == "FAILED" && strings.Contains(got.Reason, action+" failed: ") && strings.HasSuffix(got.Reason, "is not allowed to do this")
	}
	const poll = "GET /2020-05-31/distribution/E1/invalidation/I1"
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.pending, s.channel.deadline = 1000, 20*time.Second
	s.instead(poll, func(http.ResponseWriter, *http.Request) bool {
		if s.pending == 999 { // This is the second poll.
			s.revoke("cloudfront:GetInvalidation")
		}
		return false
	})
	if got := s.ask(t, "Create", deploymentProperties(), nil); !refused(got, "cloudfront:GetInvalidation") || s.called(poll) != 2 {
		t.Errorf("%d polls: %+v", s.called(poll), got)
	}

	s = newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	s.instead("GET /dst/", func(http.ResponseWriter, *http.Request) bool { s.revoke("s3:ListBucket"); return false })
	if got := s.ask(t, "Create", deploymentProperties(), nil); !refused(got, "s3:ListBucket") || s.called("GET /dst/") != 1 || s.buckets["dst"]["web/old.txt"] == "" {
		t.Errorf("%d pages: %+v", s.called("GET /dst/"), got)
	}

	files, keys := map[string][]byte{}, []string{}
	for i := range 2*simulatedResources + 1 {
		name := fmt.Sprintf("%03d", i)
		files[name], keys = nil, append(keys, "web/"+name)
	}
	for action, work := range map[string]func(deployment) error{
		"s3:PutObject":    func(d deployment) error { _, err := d.upload(t.Context(), files); return err },
		"s3:DeleteObject": func(d deployment) error { return d.remove(t.Context(), "dst", keys) },
	} {
		s = newDeploymentStage(t)
		method, changed := map[string]string{"s3:PutObject": "PUT", "s3:DeleteObject": "DELETE"}[action], map[string]bool{}
		next := s.more
		s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
			if strings.HasPrefix(operation, method+" /dst/web/") {
				if changed[operation] = true; len(changed) == simulatedResources+1 {
					s.revoke(action)
				}
			}
			return next(w, r, operation, form, body)
		}
		d := deployment{emulator: s.channel.emulator, region: "us-east-1", role: rolePrincipal{arn: "arn:aws:iam::000000000000:role/deploy"}}
		d.DestinationBucketName, d.DestinationBucketKeyPrefix = "dst", "web"
		err := work(d)
		if err == nil || !strings.HasPrefix(err.Error(), action+" failed: ") || len(changed) != 2*simulatedResources {
			t.Errorf("%s after %d files: %v", action, len(changed), err)
		}
	}
}

func TestEachDeploymentStepStatesItsRegion(t *testing.T) {
	s := newDeploymentStage(t)
	regions := map[string]string{}
	role := s.roles["deploy"]
	role.allowed = func(action, _ string, stated map[string]string) bool {
		regions[action] = stated["aws:requestedregion"]
		return stated["aws:userid"] == "string AROADEPLOY000001:deployer"
	}
	s.roles["deploy"] = role
	session, err := s.channel.emulator.assume(t.Context(), "eu-west-1", role.arn, "deployer")
	if err != nil {
		t.Fatal(err)
	}
	d := deployment{emulator: s.channel.emulator, region: "eu-west-1", role: session}
	for action, want := range map[string]string{"s3:PutObject": "string eu-west-1", "cloudfront:CreateInvalidation": "string us-east-1", "cloudfront:GetInvalidation": "string us-east-1"} {
		if err := d.allowed(t.Context(), provision.Word(action), "", "*"); err != nil || regions[action] != want {
			t.Errorf("%s: %q, %v", action, regions[action], err)
		}
	}
}

func TestBucketDeploymentRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*deploymentStage)
		more   []any
		reason string
	}{
		"idle stack":       {func(s *deploymentStage) { s.state = "CREATE_COMPLETE" }, nil, "does not belong"},
		"foreign function": {nil, []any{"TenkaFunction", map[string]string{"LogicalId": "Fn", "Name": "other"}}, "has no role or does not exist"},
		"other stack":      {func(s *deploymentStage) { s.owner = strings.Replace(testStack, "/s/", "/t/", 1) }, nil, "GetFunction failed: TenkaFunction: the function cannot be read or does not belong to the stack"},
		"no function":      {nil, []any{"TenkaFunction", nil}, "does not belong"},
		"no destination":   {nil, []any{"DestinationBucketName", nil}, "DestinationBucketName: missing"},
		"no role":          {func(s *deploymentStage) { s.status["GET /2015-03-31/functions/deployer"] = 500 }, nil, "GetFunction failed: TenkaFunction: the function cannot be read or does not belong to the stack"},
		"empty role":       {func(s *deploymentStage) { s.role = "{}" }, nil, "has no role or does not exist"},
		"odd destination":  {nil, []any{"DestinationBucketName", "dst/x"}, "DestinationBucketName: invalid bucket name"},
		"no simulation":    {func(s *deploymentStage) { s.status["SimulatePrincipalPolicy"] = 500 }, nil, "s3:GetObject failed: SourceObjectKeys: the permissions of the role of the function cannot be read"},
		"a condition": {func(s *deploymentStage) {
			role := s.roles["deploy"]
			role.keys = []string{"s3:TlsVersion"}
			s.roles["deploy"] = role
		}, nil, "has a policy with a condition that TenkaCloud Simulator cannot determine"},
		"missing source":   {nil, []any{"SourceObjectKeys", []string{"none.zip"}}, "s3:GetObject failed: SourceObjectKeys: HTTP 404"},
		"damaged source":   {func(s *deploymentStage) { s.buckets["src"]["site.zip"] = "text" }, nil, "is not a zip file"},
		"unknown metadata": {nil, []any{"SystemMetadata", map[string]string{"x": "y"}}, "SystemMetadata: unsupported key"},
		"upload fails":     {func(s *deploymentStage) { s.status["PUT /dst/web/index.html"] = 500 }, nil, "s3:PutObject failed: DestinationBucketName: HTTP 500"},
		"list without end": {func(s *deploymentStage) { s.pages = "<IsTruncated>true</IsTruncated>" }, nil, "names no further page"},
		"repeated page": {func(s *deploymentStage) {
			s.pages = "<IsTruncated>true</IsTruncated><NextContinuationToken>a</NextContinuationToken>"
		}, nil, "names no further page"},
		"too many names": {func(s *deploymentStage) {
			s.pages = "<Contents><Key>web/" + strings.Repeat("k", 14<<20) + "</Key></Contents><IsTruncated>true</IsTruncated><NextContinuationToken>NEXT</NextContinuationToken>"
		}, nil, "s3:ListBucket failed: DestinationBucketName: the names of the objects exceed 64 MiB"},
		"listing fails":        {func(s *deploymentStage) { s.status["GET /dst/"] = 500 }, nil, "s3:ListBucket failed: DestinationBucketName: HTTP 500"},
		"delete fails":         {func(s *deploymentStage) { s.status["DELETE /dst/web/old.txt"] = 500 }, nil, "s3:DeleteObject failed: DestinationBucketName: HTTP 500"},
		"invalidation fails":   {func(s *deploymentStage) { s.status["POST /2020-05-31/distribution/E1/invalidation"] = 500 }, nil, "cloudfront:CreateInvalidation failed: DistributionId: HTTP 500"},
		"key as a path":        {nil, []any{"SourceObjectKeys", []string{"../dst/other.txt"}}, "SourceObjectKeys: a key with a dot segment"},
		"prefix as a path":     {nil, []any{"DestinationBucketKeyPrefix", "web/./x"}, "DestinationBucketKeyPrefix: a key with a dot segment"},
		"access control":       {nil, []any{"SystemMetadata", map[string]string{"acl": "public-read"}}, "s3:PutObjectAcl failed: DestinationBucketName: the role"},
		"empty access control": {nil, []any{"SystemMetadata", map[string]string{"acl": ""}}, "s3:PutObjectAcl failed: DestinationBucketName: the role"},
		"bucket as a path":     {func(s *deploymentStage) { s.granted = append(s.granted, "s3:GetObject arn:aws:s3:::*") }, []any{"SourceBucketNames", []string{"src/../dst"}}, "SourceBucketNames: invalid bucket name"},
	} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		if test.change != nil {
			test.change(s)
		}
		if got := s.ask(t, "Create", deploymentProperties(test.more...), nil); got.Status != "FAILED" || !strings.Contains(got.Reason, test.reason) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	s := newDeploymentStage(t)
	s.during("UPDATE_IN_PROGRESS")
	for name, old := range map[string]map[string]any{"no": nil, "odd": {"DestinationBucketName": "a/b"}} {
		if got := s.ask(t, "Update", deploymentProperties("RetainOnDelete", "false"), old); got.Status != "FAILED" || !strings.Contains(got.Reason, "OldResourceProperties: ") {
			t.Errorf("update with %s old destination: %+v", name, got)
		}
	}
	// Only the destination of the old properties matters.
	if got := s.ask(t, "Update", deploymentProperties("RetainOnDelete", "false"), deploymentProperties("Prune", "maybe", "SourceBucketNames", nil)); got.Status != "SUCCESS" {
		t.Errorf("other old properties: %+v", got)
	}
	// A rollback gets the properties that failed as the old ones.
	s.state = "UPDATE_ROLLBACK_IN_PROGRESS"
	if got := s.ask(t, "Update", deploymentProperties("RetainOnDelete", "false"), map[string]any{"DestinationBucketName": "a/b"}); got.Status != "SUCCESS" {
		t.Errorf("rollback: %+v", got)
	}
	s = newDeploymentStage(t)
	s.during("DELETE_IN_PROGRESS")
	s.status["GET /dst/"] = 500
	if got := s.ask(t, "Delete", deploymentProperties("RetainOnDelete", "false"), nil); got.Status != "FAILED" || len(s.buckets["dst"]) != 2 {
		t.Errorf("unreadable tags: %+v", got)
	}
}

func TestPermissionChecksAreBatched(t *testing.T) {
	s := newDeploymentStage(t)
	d := deployment{emulator: s.channel.emulator, region: "us-east-1", role: rolePrincipal{arn: "arn:aws:iam::000000000000:role/deploy"}}
	resources := make([]string, simulatedResources+1)
	for i := range resources {
		resources[i] = objectARN("dst", fmt.Sprint(i))
	}
	if err := d.allowed(t.Context(), "s3:PutObject", "", resources...); err != nil || !slices.Equal(s.batches, []int{simulatedResources, 1}) {
		t.Errorf("%v %v", err, s.batches)
	}
	resources[simulatedResources] = objectARN("src", "x")
	if err := d.allowed(t.Context(), "s3:PutObject", "", resources...); err == nil {
		t.Error("the last batch was not checked")
	}
}

// Somebody else can store files at the place after the answer. A deletion that is
// still under way then would remove them.
func TestAFailedDeploymentAnswersAfterItsLastRequest(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("DELETE_IN_PROGRESS")
	s.buckets["dst"]["web/index.html"] = "value"
	s.status["DELETE /dst/web/old.txt"] = http.StatusInternalServerError
	var ended atomic.Bool
	both, handler := make(chan struct{}), s.server.Config.Handler
	s.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "DELETE /dst/web/old.txt":
			<-both
		case "DELETE /dst/web/index.html":
			close(both)
			time.Sleep(300 * time.Millisecond) // The other deletion fails in this time.
			defer ended.Store(true)
		}
		handler.ServeHTTP(w, r)
	})
	if got := s.ask(t, "Delete", deploymentProperties("RetainOnDelete", "false"), nil); got.Status != "FAILED" || !ended.Load() || len(s.buckets["dst"]) != 2 {
		t.Errorf("%+v before the last answer, left %q", got, s.buckets["dst"])
	}
}

func TestParallelStopsAtTheFirstError(t *testing.T) {
	var ran atomic.Int32
	failed := errors.New("failed")
	if err := parallel(t.Context(), 1000, func(context.Context, int) error { ran.Add(1); return failed }); err != failed || ran.Load() > 2*deploymentUploads {
		t.Errorf("%v after %d", err, ran.Load())
	}
	ran.Store(0)
	if err := parallel(t.Context(), 100, func(context.Context, int) error { ran.Add(1); return nil }); err != nil || ran.Load() != 100 {
		t.Errorf("%v after %d", err, ran.Load())
	}
}

func TestScalableTargetTags(t *testing.T) {
	const target = "table/t|dynamodb:table:WriteCapacityUnits|dynamodb"
	tag := func(pairs ...string) []any {
		tags := []any{}
		for i := 0; i < len(pairs); i += 2 {
			tags = append(tags, map[string]string{"Key": pairs[i], "Value": pairs[i+1]})
		}
		return tags
	}
	describe := `DescribeScalableTargets {"ResourceIds":["table/t"],"ScalableDimension":"dynamodb:table:WriteCapacityUnits","ServiceNamespace":"dynamodb"}`
	for name, test := range map[string]struct {
		kind       string
		target     string
		properties map[string]any
		old        map[string]any
		calls      []string // nil when the request must fail before any call
	}{
		"create":           {"Create", target, map[string]any{"Target": target, "Tags": tag("a", "1", "b", "2")}, nil, []string{describe, `TagResource {"ResourceARN":"arn:target","Tags":{"a":"1","b":"2"}}`}},
		"update":           {"Update", target, map[string]any{"Target": target, "Tags": tag("b", "3")}, map[string]any{"Target": target, "Tags": tag("a", "1", "b", "2")}, []string{describe, `UntagResource {"ResourceARN":"arn:target","TagKeys":["a"]}`, `TagResource {"ResourceARN":"arn:target","Tags":{"b":"3"}}`}},
		"new target":       {"Update", target, map[string]any{"Target": target, "Tags": tag("b", "3")}, map[string]any{"Target": "x|y|z", "Tags": tag("a", "1")}, []string{describe, `TagResource {"ResourceARN":"arn:target","Tags":{"b":"3"}}`}},
		"no tags left":     {"Update", target, map[string]any{"Target": target, "Tags": tag()}, map[string]any{"Target": target, "Tags": tag("a", "1")}, []string{describe, `UntagResource {"ResourceARN":"arn:target","TagKeys":["a"]}`}},
		"tags as they are": {"Update", target, map[string]any{"Target": target, "Tags": tag("a", "1")}, map[string]any{"Target": target, "Tags": tag("a", "1", "gone", "1")}, []string{describe}},
		"other target":     {"Create", "table/u|d|n", map[string]any{"Target": target, "Tags": tag("a", "1")}, nil, nil},
		"malformed":        {"Create", target, map[string]any{"Target": target, "Tags": "a"}, nil, nil},
		"malformed old":    {"Update", target, map[string]any{"Target": target, "Tags": tag("a", "1")}, map[string]any{"Tags": "a"}, nil},
		"not a target":     {"Create", "text", map[string]any{"Target": "text", "Tags": tag("a", "1")}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newDeploymentStage(t)
			s.channel.deadline = 3 * time.Second
			s.resources = map[string]string{"Scale": listed("AWS::ApplicationAutoScaling::ScalableTarget", "CREATE_COMPLETE", test.target), "ScaleTenkaTags": listed(provision.TagsType, strings.ToUpper(test.kind)+"_IN_PROGRESS", "")}
			request := map[string]any{"RequestType": test.kind, "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags",
				"ResourceType": provision.TagsType, "ResourceProperties": test.properties}
			if test.old != nil {
				request["OldResourceProperties"], request["PhysicalResourceId"] = test.old, "before"
				s.tagged = map[string]string{"a": "1", "b": "2"}
			}
			if got := s.send(t, request); (got.Status == "SUCCESS") != (test.calls != nil) || !slices.Equal(s.scaling, test.calls) || test.calls != nil && got.PhysicalResourceId != target+"|tags" {
				t.Errorf("%+v %q", got, s.scaling)
			}
			s.scaling = nil
			s.state = "UPDATE_COMPLETE"
			if got := s.send(t, request); got.Status != "FAILED" || s.scaling != nil {
				t.Errorf("an idle stack changed tags: %+v", got)
			}
			s.state, s.resources["Scale"] = "UPDATE_IN_PROGRESS", listed("AWS::SNS::Topic", "CREATE_COMPLETE", test.target)
			if got := s.send(t, request); got.Status != "FAILED" || s.scaling != nil {
				t.Errorf("another type of resource was tagged: %+v", got)
			}
			request["RequestType"], request["PhysicalResourceId"] = "Delete", "p"
			s.resources["ScaleTenkaTags"] = listed(provision.TagsType, "DELETE_IN_PROGRESS", "p")
			s.status["GetTemplate"] = 500
			if got := s.send(t, request); (got.Status == "SUCCESS") != untagged(test.properties) || got.PhysicalResourceId != "p" || s.scaling != nil {
				t.Errorf("delete: %+v", got)
			}
		})
	}
	for _, operation := range []string{"DescribeScalableTargets", "ListTagsForResource", "TagResource", "UntagResource"} {
		s := newDeploymentStage(t)
		s.tagged = map[string]string{"a": "1"}
		s.status[operation] = 400
		s.resources = map[string]string{"Scale": listed("AWS::ApplicationAutoScaling::ScalableTarget", "CREATE_COMPLETE", target), "ScaleTenkaTags": listed(provision.TagsType, "UPDATE_IN_PROGRESS", "")}
		if got := s.send(t, map[string]any{"RequestType": "Update", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": "before", "ResourceType": provision.TagsType,
			"ResourceProperties": map[string]any{"Target": target, "Tags": tag("b", "1")}, "OldResourceProperties": map[string]any{"Target": target, "Tags": tag("a", "1")}}); got.Status != "FAILED" || got.PhysicalResourceId != "before" {
			t.Errorf("%s failed: %+v", operation, got)
		}
	}
}

// untagged reports properties that never gave a target a tag.
func untagged(properties map[string]any) bool {
	tags, valid := properties["Tags"].([]any)
	return valid && len(tags) == 0
}

// A template that drops its Tags loses the resource that applied them.
func TestDroppedTagsLeaveTheTarget(t *testing.T) {
	const target = "table/t|dynamodb:table:WriteCapacityUnits|dynamodb"
	scale := func(properties string) string {
		return `"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Properties":{"MaxCapacity":2` + properties + `}}`
	}
	describe := `DescribeScalableTargets {"ResourceIds":["table/t"],"ScalableDimension":"dynamodb:table:WriteCapacityUnits","ServiceNamespace":"dynamodb"}`
	untag := []string{describe, `UntagResource {"ResourceARN":"arn:target","TagKeys":["a","b"]}`}
	for name, test := range map[string]struct {
		template, target, state string
		calls                   []string
	}{
		"dropped":             {testTemplate(scale("")), listed(provision.TargetType, "UPDATE_COMPLETE", target), "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", untag},
		"replaced":            {testTemplate(scale("")), listed(provision.TargetType, "UPDATE_COMPLETE", "table/u|d|n"), "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", nil},
		"moved to the helper": {testTemplate(scale(""), `"ScaleTenkaTags":{"Type":"`+provision.TagsType+`"}`), listed(provision.TargetType, "UPDATE_COMPLETE", target), "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", nil},
		"another type":        {testTemplate(scale("")), listed("AWS::SNS::Topic", "UPDATE_COMPLETE", target), "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", nil},
		"stack deletion":      {testTemplate(scale(`,"Tags":[{"Key":"a","Value":"1"}]`)), listed(provision.TargetType, "DELETE_COMPLETE", target), "DELETE_IN_PROGRESS", nil},
		"no target":           {testTemplate(`"T":{"Type":"AWS::SNS::Topic"}`), "", "DELETE_IN_PROGRESS", nil},
		"ending":              {testTemplate(scale("")), listed(provision.TargetType, "DELETE_IN_PROGRESS", target), "DELETE_IN_PROGRESS", nil},
		"nobody asks":         {testTemplate(scale("")), listed(provision.TargetType, "UPDATE_COMPLETE", target), "UPDATE_COMPLETE", nil},
	} {
		s := newDeploymentStage(t)
		s.state, s.resources = test.state, map[string]string{"ScaleTenkaTags": listed(provision.TagsType, "DELETE_IN_PROGRESS", target+"|tags")}
		if test.target != "" {
			s.resources["Scale"] = test.target
		}
		s.template, s.tagged = test.template, map[string]string{"a": "1", "b": "2", "own": "3"}
		request := map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": target + "|tags",
			"ResourceType": provision.TagsType, "ResourceProperties": map[string]any{"Target": target, "Tags": []any{map[string]string{"Key": "a", "Value": "1"}, map[string]string{"Key": "b", "Value": "2"}}}}
		if got := s.send(t, request); got.Status != "SUCCESS" || got.PhysicalResourceId != target+"|tags" || !slices.Equal(s.scaling, test.calls) {
			t.Errorf("%s: %+v %q", name, got, s.scaling)
		}
	}
}

// A description without its parts says nothing about the target. One whose
// deletion has begun needs no ID any more.
func TestAPartOfAResourceDoesNotEndItsTags(t *testing.T) {
	const target = "table/t|dynamodb:table:WriteCapacityUnits|dynamodb"
	whole := listed(provision.TargetType, "UPDATE_COMPLETE", target)
	for name, test := range map[string]struct {
		first, then, status string
		untagged            bool
	}{
		"only a type":            {"<ResourceType>" + provision.TargetType + "</ResourceType>", "", "FAILED", false},
		"no ID":                  {listed(provision.TargetType, "UPDATE_COMPLETE", ""), "", "FAILED", false},
		"no status":              {listed(provision.TargetType, "", target), "", "FAILED", false},
		"complete later":         {"<ResourceType>" + provision.TargetType + "</ResourceType>", whole, "SUCCESS", true},
		"deleted, without an ID": {listed(provision.TargetType, "DELETE_COMPLETE", ""), "", "SUCCESS", false},
	} {
		s := newDeploymentStage(t)
		s.channel.patience = 300 * time.Millisecond
		s.resources = map[string]string{"Scale": test.first, "ScaleTenkaTags": listed(provision.TagsType, "DELETE_IN_PROGRESS", target+"|tags")}
		s.tagged = map[string]string{"a": "1"}
		s.template = testTemplate(`"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Properties":{"MaxCapacity":2}}`)
		reads := 0
		s.instead("DescribeStackResource", func(http.ResponseWriter, *http.Request) bool {
			if reads++; reads == 2 && test.then != "" {
				s.resources["Scale"] = test.then
			}
			return false
		})
		got := s.send(t, map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": target + "|tags",
			"ResourceType": provision.TagsType, "ResourceProperties": map[string]any{"Target": target, "Tags": []any{map[string]string{"Key": "a", "Value": "1"}}}})
		if untagged := slices.ContainsFunc(s.scaling, func(call string) bool { return strings.HasPrefix(call, "UntagResource") }); got.Status != test.status || untagged != test.untagged {
			t.Errorf("%s: %+v %q", name, got, s.scaling)
		}
	}
	s := newDeploymentStage(t)
	s.instead("DescribeScalableTargets", func(w http.ResponseWriter, _ *http.Request) bool {
		fmt.Fprint(w, `{"ScalableTargets":[{}]}`)
		return true
	})
	if arn, err := s.channel.targetARN(t.Context(), "us-east-1", target); err == nil {
		t.Errorf("a target without an ARN: %q", arn)
	}
}

// Each attempt can fail in another part. Only a template and a target that one
// attempt read whole decide, although two halves could be right.
func TestTheTagsOfATargetNeedOneWholeAttempt(t *testing.T) {
	const target = "table/t|dynamodb:table:WriteCapacityUnits|dynamodb"
	scale := func(tags string) string {
		return testTemplate(`"Scale":{"Type":"AWS::ApplicationAutoScaling::ScalableTarget","Properties":{"MaxCapacity":2` + tags + `}}`)
	}
	tagged, plain := scale(`,"Tags":[{"Key":"a","Value":"1"}]`), scale("")
	for name, test := range map[string]struct {
		templates []string // the last one stays
		unread    int      // attempts that cannot read the target
		status    string
		untagged  bool
	}{
		"tags, then no template":       {[]string{tagged, ""}, 1, "FAILED", false},
		"no tags, then no template":    {[]string{plain, ""}, 1, "FAILED", false},
		"tags, then none":              {[]string{tagged, plain}, 1, "SUCCESS", true},
		"no template between the two":  {[]string{tagged, "", plain}, 1, "SUCCESS", true},
		"text, then a template":        {[]string{"text", plain}, 0, "SUCCESS", true},
		"only text":                    {[]string{"text"}, 0, "FAILED", false},
		"a target that is always gone": {[]string{plain}, 1 << 20, "FAILED", false},
	} {
		s := newDeploymentStage(t)
		s.channel.patience = 500 * time.Millisecond
		s.resources = map[string]string{"Scale": listed(provision.TargetType, "UPDATE_COMPLETE", target), "ScaleTenkaTags": listed(provision.TagsType, "DELETE_IN_PROGRESS", target+"|tags")}
		s.failing["DescribeStackResource"], s.tagged = test.unread, map[string]string{"a": "1"}
		s.instead("GetTemplate", func(w http.ResponseWriter, _ *http.Request) bool {
			template := test.templates[0]
			if len(test.templates) > 1 {
				test.templates = test.templates[1:]
			}
			if template == "" {
				fmt.Fprint(w, "<R/>")
				return true
			}
			s.template = template
			return false
		})
		got := s.send(t, map[string]any{"RequestType": "Delete", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "ScaleTenkaTags", "PhysicalResourceId": target + "|tags",
			"ResourceType": provision.TagsType, "ResourceProperties": map[string]any{"Target": target, "Tags": []any{map[string]string{"Key": "a", "Value": "1"}}}})
		if untagged := slices.ContainsFunc(s.scaling, func(call string) bool { return strings.HasPrefix(call, "UntagResource") }); got.Status != test.status || untagged != test.untagged {
			t.Errorf("%s: %+v %q", name, got, s.scaling)
		}
	}
}

// A rollback lists a resource as complete, or not at all, while the stack
// changes it.
func TestARollbackGetsItsAnswers(t *testing.T) {
	const pool = "us-east-1_Abc123"
	update := newDeploymentStage(t)
	update.state = "UPDATE_ROLLBACK_IN_PROGRESS"
	update.resources = map[string]string{"Pool": listed("AWS::Cognito::UserPool", "UPDATE_COMPLETE", pool), "PoolTenkaMfa": listed(provision.MFAType, "UPDATE_COMPLETE", pool+"|mfa")}
	request := map[string]any{"RequestType": "Update", "ResponseURL": "https://" + update.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "PoolTenkaMfa", "PhysicalResourceId": pool + "|mfa",
		"ResourceType": provision.MFAType, "ResourceProperties": map[string]any{"UserPoolId": pool, "MfaConfiguration": "OPTIONAL"}, "OldResourceProperties": map[string]any{"UserPoolId": pool, "MfaConfiguration": "ON"}}
	if got := update.send(t, request); got.Status != "SUCCESS" || got.PhysicalResourceId != pool+"|mfa" || update.called("SetUserPoolMfaConfig") != 1 {
		t.Errorf("update rollback: %+v", got)
	}
	update.state = "UPDATE_ROLLBACK_COMPLETE"
	if got := update.send(t, request); got.Status != "FAILED" || !strings.Contains(got.Reason, "does not belong") || update.called("SetUserPoolMfaConfig") != 1 {
		t.Errorf("after the rollback: %+v", got)
	}

	create := newDeploymentStage(t)
	create.during("DELETE_IN_PROGRESS")
	create.state, create.rollback = "ROLLBACK_IN_PROGRESS", true
	create.buckets["dst"] = map[string]string{"web/index.html": "x", "other.txt": "y"}
	if got := create.ask(t, "Delete", deploymentProperties("RetainOnDelete", "false"), nil); got.Status != "SUCCESS" || len(create.buckets["dst"]) != 2 {
		t.Errorf("deletion during a create rollback: %+v %q", got, create.buckets["dst"])
	}
}

func TestAnAnswerIsSentUntilTheEmulatorTakesIt(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	message := []byte(s.deployment(t, "r1", deploymentProperties("DistributionId", nil)))
	for _, status := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout, http.StatusBadGateway} {
		s.status["PUT /answer"] = status
		ctx, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
		before := s.called("PUT /answer")
		if err := s.channel.answer(ctx, "us-east-1", time.Now(), message); err == nil || s.called("PUT /answer") < before+2 {
			t.Errorf("HTTP %d ended the request: %v", status, err)
		}
		stop()
	}
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		s.status["PUT /answer"] = status
		if err := s.channel.answer(t.Context(), "us-east-1", time.Now(), message); err != nil {
			t.Errorf("HTTP %d: %v", status, err)
		}
	}
	if len(s.paths) != 2 {
		t.Errorf("the work ran again: %q", s.paths)
	}
	// Nobody waits for the answer to an old request.
	s.status["PUT /answer"] = http.StatusBadGateway
	before := s.called("PUT /answer")
	if err := s.channel.answer(t.Context(), "us-east-1", time.Now().Add(-2*time.Hour), []byte(s.deployment(t, "old", deploymentProperties()))); err != nil || s.called("PUT /answer") != before+1 {
		t.Errorf("an old request: %v after %d attempts", err, s.called("PUT /answer")-before)
	}
}

// A creation that is too long to report ends with a deletion, which has the same
// properties and reports none of them.
func TestAnAnswerFitsCloudFormation(t *testing.T) {
	long := strings.Repeat("a", answerLimit)
	for name, test := range map[string]struct {
		properties map[string]any
		uploads    int
	}{
		"known before the uploads":  {deploymentProperties("DestinationBucketArn", long, "RetainOnDelete", "false"), 0},
		"known from their versions": {deploymentProperties("OutputObjectVersionIds", "true", "Extract", "false", "RetainOnDelete", "false"), 1},
	} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.instead("PUT /dst/web/site.zip", func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("X-Amz-Version-Id", long)
			s.paths, s.buckets["dst"]["web/site.zip"] = append(s.paths, r.RequestURI), "x"
			return true
		})
		got := s.ask(t, "Create", test.properties, nil)
		if got.Status != "FAILED" || !strings.Contains(got.Reason, "4096 bytes") || got.Data != nil || len(s.paths) != test.uploads {
			t.Errorf("%s: %+v after %d uploads", name, got, len(s.paths))
		}
		s.state = "ROLLBACK_IN_PROGRESS"
		if got = s.remove(t, got.PhysicalResourceId, test.properties); got.Status != "SUCCESS" || got.Data != nil {
			t.Errorf("%s, deletion: %+v", name, got)
		}
	}
	s := newDeploymentStage(t)
	if got := s.ask(t, "Delete", deploymentProperties("DestinationBucketArn", long), nil); got.Status != "SUCCESS" || got.Data != nil {
		t.Errorf("a deletion: %+v", got)
	}
}

// secret stands for a value that only a reader of the template may know. It is
// valid as the name of a bucket, an object or a function, and not as a code.
const secret = "sentinel-7f3a"

// The events of a stack show the reason of a failure.
func TestAReasonHoldsNoValueOfTheRequest(t *testing.T) {
	shapes := []any{secret, []any{secret}, []any{secret, secret}, map[string]any{secret: secret}, []any{map[string]any{secret: secret}}, []any{map[string]any{secret: map[string]any{secret: 1, "b": 2}}}, []any{map[string]any{"markerEncodings": map[string]any{"<<m>>": secret}}}, "[z-" + secret, []any{"[z-" + secret}, map[string]any{"acl": secret}, map[string]any{"LogicalId": secret, "Name": secret}}
	failed := map[string]bool{}
	s := newDeploymentStage(t)
	s.channel.patience = 0
	s.instead("GET /2015-03-31/functions/"+secret, func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusForbidden); return true })
	fields := reflect.TypeFor[provision.BucketDeployment]()
	for i := range fields.NumField() {
		field := fields.Field(i).Name
		for _, value := range shapes {
			for _, kind := range []string{"Create", "Update", "Delete"} {
				s.during(strings.ToUpper(kind) + "_IN_PROGRESS")
				base := []any{"RetainOnDelete", "false", "WaitForDistributionInvalidation", "false"}
				changed, plain := deploymentProperties(append(base, field, value)...), deploymentProperties(append(base, "DestinationBucketKeyPrefix", "docs")...)
				asks := []customResponse{s.ask(t, kind, changed, plain)}
				if kind == "Update" {
					asks = append(asks, s.ask(t, kind, plain, changed))
				}
				for _, got := range asks {
					if got.Status == "FAILED" {
						failed[field] = true
					}
					if strings.Contains(got.Reason, secret) || got.Status == "FAILED" && !strings.Contains(got.Reason, " failed: ") {
						t.Errorf("%s with %v in %s: %s", kind, value, field, got.Reason)
					}
				}
			}
		}
	}
	for _, field := range []string{"SourceBucketNames", "SourceObjectKeys", "SourceMarkers", "SourceMarkersConfig", "DestinationBucketName", "DestinationBucketKeyPrefix", "Extract", "Prune", "Exclude", "Include", "UserMetadata", "SystemMetadata", "DistributionId", "DistributionPaths", "TenkaFunction"} {
		if !failed[field] {
			t.Errorf("no value of %s failed", field)
		}
	}
	for _, field := range []string{"RequestType", "ResourceType", "LogicalResourceId", "PhysicalResourceId", "RequestId"} {
		for kind, properties := range map[string]map[string]any{provision.DeploymentType: deploymentProperties(), provision.TagsType: {"Target": secret, "Tags": secret}, provision.MFAType: {"UserPoolId": secret, "MfaConfiguration": secret}} {
			request := map[string]any{"RequestType": "Create", "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "RequestId": "r1", "LogicalResourceId": "Deploy", "ResourceType": kind, "ResourceProperties": properties}
			request[field] = secret
			if got := s.send(t, request); got.Status != "FAILED" || strings.Contains(got.Reason, secret) || !strings.Contains(got.Reason, " failed: ") {
				t.Errorf("%s in %s: %+v", field, kind, got)
			}
		}
	}
}

func TestAReasonHoldsNoTextOfAnotherService(t *testing.T) {
	seen := map[string]bool{"PUT /answer": true}
	for _, kind := range []string{"Create", "Delete"} {
		properties := deploymentProperties("RetainOnDelete", "false")
		plain := newDeploymentStage(t)
		plain.during(strings.ToUpper(kind) + "_IN_PROGRESS")
		if got := plain.ask(t, kind, properties, nil); got.Status != "SUCCESS" {
			t.Fatal(got)
		}
		for _, call := range plain.calls {
			_, operation, _ := strings.Cut(call, " ")
			// A deletion reads the tags of the bucket at the address of its list.
			if seen[operation] && (kind == "Create" || operation != "GET /dst/") {
				continue
			}
			seen[operation] = true
			for name, answer := range map[string]struct {
				status int
				body   string
			}{
				"a refusal":        {http.StatusForbidden, "<Error><Code>" + secret + "</Code><Message>" + secret + "</Message></Error>"},
				"text":             {http.StatusOK, secret},
				"another document": {http.StatusOK, "<Other><Id>" + secret + "</Id><Status>" + secret + "</Status></Other>"},
				"a redirect":       {http.StatusFound, secret},
			} {
				s := newDeploymentStage(t)
				s.during(strings.ToUpper(kind) + "_IN_PROGRESS")
				s.channel.deadline, s.channel.patience = 10*time.Second, 200*time.Millisecond
				s.instead(operation, func(w http.ResponseWriter, _ *http.Request) bool {
					w.WriteHeader(answer.status)
					fmt.Fprint(w, answer.body)
					return true
				})
				if got := s.ask(t, kind, properties, nil); strings.Contains(got.Reason, secret) || got.Status == "FAILED" && !strings.Contains(got.Reason, " failed: ") || got.Status != "FAILED" && !strings.HasPrefix(operation, "PUT /dst/") {
					t.Errorf("%s: %s to %s: %+v", kind, name, operation, got)
				}
			}
		}
	}
	for _, operation := range []string{"GetRole", "SimulatePrincipalPolicy", "GET /src/site.zip", "GET /dst/", "PUT /dst/web/index.html", "DELETE /dst/web/old.txt", "GET /2015-03-31/functions/deployer", "POST /2020-05-31/distribution/E1/invalidation"} {
		if !seen[operation] {
			t.Errorf("%s was not called", operation)
		}
	}
	// An error of any other kind has no public text.
	if body, err := (customResponse{}).refuse(errors.New(secret)); err != nil || !strings.Contains(string(body), `"Reason":"TenkaCloud Simulator: CustomResource failed: an unexpected error"`) {
		t.Errorf("%s %v", body, err)
	}
}

func TestOnlyOneDeploymentHasItsFilesInMemory(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("CREATE_IN_PROGRESS")
	read, stored := 0, 0
	s.instead("GET /src/site.zip", func(http.ResponseWriter, *http.Request) bool {
		if stored != 2*read {
			t.Errorf("deployment %d reads its source after %d uploads", read+1, stored)
		}
		read++
		return false
	})
	next := s.more
	s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
		if strings.HasPrefix(operation, "PUT /dst/") {
			stored++
		}
		return next(w, r, operation, form, body)
	}
	var copies sync.WaitGroup
	for _, prefix := range []string{"a", "b", "c"} {
		copies.Add(1)
		go func() {
			defer copies.Done()
			d, err := parseDeployment(propertiesOf(t, deploymentProperties("DestinationBucketKeyPrefix", prefix, "DistributionId", nil)))
			if err == nil {
				_, _, err = deployment{BucketDeployment: d, emulator: s.channel.emulator, region: "us-east-1", role: rolePrincipal{arn: "arn:aws:iam::000000000000:role/deploy"}, copying: &s.channel.copying}.run(t.Context(), customRequest{RequestType: "Create"})
			}
			if err != nil {
				t.Error(err)
			}
		}()
	}
	copies.Wait()
	if read != 3 || stored != 6 {
		t.Errorf("%d reads, %d uploads", read, stored)
	}
}

func TestADeploymentWaitsForAnotherOneOnlyForItsOwnTime(t *testing.T) {
	s := newDeploymentStage(t)
	release, err := s.channel.copying.write(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	s.channel.deadline = 300 * time.Millisecond
	s.during("UPDATE_IN_PROGRESS")
	if got := s.ask(t, "Update", deploymentProperties(), deploymentProperties()); got.Status != "FAILED" || !strings.Contains(got.Reason, "did not finish in time") || s.called("GET /src/site.zip") != 0 {
		t.Errorf("a copy: %+v", got)
	}
	s.during("DELETE_IN_PROGRESS")
	if got := s.ask(t, "Delete", deploymentProperties("RetainOnDelete", false), nil); got.Status != "FAILED" || !strings.Contains(got.Reason, "did not finish in time") || s.called("GET /dst/") != 0 || s.buckets["dst"]["web/old.txt"] == "" {
		t.Errorf("a deletion of files: %+v", got)
	}
	s.channel.deadline = time.Minute
	if got := s.ask(t, "Delete", deploymentProperties(), nil); got.Status != "SUCCESS" {
		t.Errorf("a deletion that keeps the files: %+v", got)
	}
}

// stoppingContext ends when the work asks for its state often enough after left
// is set.
type stoppingContext struct {
	context.Context
	left atomic.Int64
	stop context.CancelFunc
}

func (c *stoppingContext) Err() error {
	if c.left.Load() > 0 && c.left.Add(-1) == 0 {
		c.stop()
	}
	return c.Context.Err()
}

// The time of a deployment can end while it reads its archives or replaces its
// markers. The next deployment waits for the memory.
func TestADeploymentEndsInTheMiddleOfItsLocalWork(t *testing.T) {
	ended := 0
	for left := int64(1); ; left++ {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		ctx, stop := context.WithCancel(t.Context())
		working := &stoppingContext{Context: ctx, stop: stop}
		s.instead("GET /src/site.zip", func(http.ResponseWriter, *http.Request) bool { working.left.Store(left); return false })
		request, properties := customRequest{sent: time.Now()}, deploymentProperties("DistributionId", nil)
		if err := json.Unmarshal([]byte(s.deployment(t, "r1", properties)), &request); err != nil {
			t.Fatal(err)
		}
		answer, err := s.channel.work(working, "us-east-1", request)
		stop()
		s.mu.Lock() // The first upload can go on after its caller has left.
		uploads := len(s.paths)
		s.mu.Unlock()
		if uploads != 0 {
			break // The local work before the first upload was done.
		}
		ended++
		if err != nil || !strings.Contains(string(answer), `"FAILED"`) || !strings.Contains(string(answer), "did not finish in time") {
			t.Errorf("ended at question %d: %s %v", left, answer, err)
		}
		if got := s.ask(t, "Create", properties, nil); got.Status != "SUCCESS" {
			t.Fatalf("the next deployment after question %d: %+v", left, got)
		}
	}
	// Each of the two entries is read and has its marker replaced.
	if ended < 8 {
		t.Errorf("the local work could end at only %d places", ended)
	}
}

// Between two requests, a deployment looks at every file several times.
func TestEveryPassOverTheFilesEndsWithItsContext(t *testing.T) {
	const many = 400
	files, keys, archived := map[string][]byte{}, []string{}, []string{}
	var page strings.Builder
	for i := range many {
		name := strconv.Itoa(1000 + i)
		files[name], keys, archived = nil, append(keys, "web/"+name), append(archived, name, "")
		fmt.Fprintf(&page, "<Contents><Key>web/%s</Key><LastModified>2025-01-01T00:00:00.000Z</LastModified><Size>1</Size></Contents>", name)
	}
	for name, test := range map[string]struct {
		after  string // the last request before the passes, or none
		passes int    // before the next request, with the ones of the archive
		work   func(ctx context.Context, d deployment) error
	}{
		"an upload":  {"", 2, func(ctx context.Context, d deployment) error { _, err := d.upload(ctx, files); return err }},
		"a deletion": {"", 1, func(ctx context.Context, d deployment) error { return d.remove(ctx, "dst", keys) }},
		"a publication": {"GET /src/site.zip", 9, func(ctx context.Context, d deployment) error {
			_, err := d.replace(ctx)
			return err
		}},
		"a pruning": {"GET /dst/", 3, func(ctx context.Context, d deployment) error {
			return d.prune(ctx, nil)
		}},
		"the end of a place": {"GET /dst/", 3, func(ctx context.Context, d deployment) error {
			return d.vacate(ctx, customRequest{RequestType: "Delete"}, d.BucketDeployment, "")
		}},
	} {
		for _, left := range []int{1, test.passes * many / 2, test.passes * many, 0} { // 0: The work comes to its end.
			s := newDeploymentStage(t)
			s.buckets["src"]["site.zip"] = zipped(t, archived...)
			ctx, stop := context.WithCancel(t.Context())
			working := &stoppingContext{Context: ctx, stop: stop}
			if test.after == "" {
				working.left.Store(int64(left))
			}
			s.instead(test.after, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Query().Has("tagging") {
					return false
				}
				working.left.Store(int64(left))
				if test.after == "GET /dst/" {
					fmt.Fprintf(w, "<ListBucketResult>%s</ListBucketResult>", page.String())
				}
				return test.after == "GET /dst/"
			})
			d, err := parseDeployment(propertiesOf(t, deploymentProperties("SourceMarkers", nil, "Prune", strconv.FormatBool(name == "a pruning"))))
			if err != nil {
				t.Fatal(err)
			}
			err = test.work(working, deployment{BucketDeployment: d, emulator: s.channel.emulator, region: "us-east-1", role: rolePrincipal{arn: "arn:aws:iam::000000000000:role/deploy"}, copying: &s.channel.copying, since: time.Now()})
			stop()
			switch last := strings.Join(s.calls[max(len(s.calls)-1, 0):], ""); {
			case left == 0 && err != nil:
				t.Errorf("%s: %v", name, err)
			case left != 0 && (err == nil || test.after == "" && last != "" || !strings.HasSuffix(last, test.after)):
				t.Errorf("%s: after %d questions: %v, and the last request was %q", name, left, err, last)
			}
		}
	}
}

func TestAFailedChangeKeepsTheResource(t *testing.T) {
	s := newDeploymentStage(t)
	s.during("UPDATE_IN_PROGRESS")
	s.status["GET /dst/"] = 500
	if got := s.ask(t, "Update", deploymentProperties(), deploymentProperties()); got.Status != "FAILED" || got.PhysicalResourceId != createdAs(t, deploymentProperties()) {
		t.Errorf("%+v", got)
	}
	for _, kind := range []string{"Update", "Delete"} {
		if got := s.send(t, map[string]any{"RequestType": kind, "ResponseURL": "https://" + s.server.Listener.Addr().String() + "/answer", "StackId": testStack, "LogicalResourceId": "Deploy", "ResourceType": provision.DeploymentType, "ResourceProperties": deploymentProperties()}); got.Status != "FAILED" || !strings.Contains(got.Reason, "needs a physical resource ID") {
			t.Errorf("%s without a resource: %+v", kind, got)
		}
	}
}

// The destination can hold an object with the name of a source.
func TestVersionsOfSourcesThatWereNotCopied(t *testing.T) {
	properties := deploymentProperties("OutputObjectVersionIds", "true", "Prune", "false")
	for name, test := range map[string]struct {
		change func(*deploymentStage)
		want   any // nil for a failure
	}{
		"absent":     {func(*deploymentStage) {}, []any{""}},
		"present":    {func(s *deploymentStage) { s.buckets["dst"]["web/site.zip"] = "x" }, []any{"old-site.zip"}},
		"unreadable": {func(s *deploymentStage) { s.status["HEAD /dst/web/site.zip"] = 500 }, nil},
		"no access": {func(s *deploymentStage) {
			s.granted = slices.DeleteFunc(s.granted, func(g string) bool { return g == "s3:GetObject arn:aws:s3:::dst/*" })
		}, nil},
	} {
		s := newDeploymentStage(t)
		s.during("CREATE_IN_PROGRESS")
		s.granted = append(s.granted, "s3:GetObject arn:aws:s3:::dst/*")
		test.change(s)
		if got := s.ask(t, "Create", properties, nil); (got.Status == "SUCCESS") != (test.want != nil) || !reflect.DeepEqual(got.Data["SourceObjectVersionIds"], test.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestBucketDeploymentSourcesShareOneLimit(t *testing.T) {
	s := newDeploymentStage(t)
	s.buckets["src"]["a.zip"], s.buckets["src"]["b.zip"] = "123", "45"
	s.granted = append(s.granted, "s3:GetObject arn:aws:s3:::src/*")
	d := deployment{emulator: s.channel.emulator, region: "us-east-1", role: rolePrincipal{arn: "arn:aws:iam::000000000000:role/deploy"}}
	d.SourceBucketNames, d.SourceObjectKeys = []string{"src", "src"}, []string{"a.zip", "b.zip"}
	if _, err := d.sources(t.Context(), 5); err != nil {
		t.Error(err)
	}
	if _, err := d.sources(t.Context(), 4); err == nil {
		t.Error("the archives together exceed the limit")
	}
}
