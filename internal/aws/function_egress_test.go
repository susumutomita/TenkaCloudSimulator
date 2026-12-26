package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	egressTestBucket = "/tenka-egress-000000000000-us-east-1"
	egressTestRole   = "arn:aws:iam::000000000000:role/team/reports"
	egressTestSender = "AROATESTROLE0001:reports-export"
	egressTestARN    = "arn:aws:sts::000000000000:assumed-role/reports/reports-export"
	egressOperator   = "arn:aws:iam::000000000000:user/emulator"
)

// egressCloud adds queues, buckets and roles to fakeEmulator. Its fields are
// guarded by the lock of fakeEmulator.
type egressCloud struct {
	*fakeEmulator
	buckets map[string]string            // path to policy
	queues  map[string]map[string]string // name to attributes
	waiting map[string][]map[string]any  // name to messages
	order   []string                     // "<operation> <queue>" for queue changes
	allowed map[string]bool              // "<action> <resource>"
	workers map[string]string            // Lambda function to its role
	older   map[string][]string          // Lambda function to the roles of its versions
	created string                       // the last CreateBucket body
	endless bool                         // lists always name a next page
}

func newEgressCloud(t *testing.T) *egressCloud {
	c := &egressCloud{fakeEmulator: newFakeEmulator(t), buckets: map[string]string{}, queues: map[string]map[string]string{}, waiting: map[string][]map[string]any{}, allowed: map[string]bool{},
		workers: map[string]string{"reports-export": egressTestRole, "reports-import": egressTestRole}, older: map[string][]string{}}
	c.more = c.serve
	c.roles["reports"] = fakeRole{arn: egressTestRole, id: "AROATESTROLE0001", allowed: func(action, resource string, _ map[string]string) bool { return c.allowed[action+" "+resource] }}
	return c
}

func (c *egressCloud) serve(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
	var input struct {
		QueueName, QueueUrl, MessageBody, QueueNamePrefix string
		Attributes                                        map[string]string
		MessageSystemAttributeNames                       []string
	}
	_ = json.Unmarshal(body, &input)
	answer := func(value any) bool { return json.NewEncoder(w).Encode(value) == nil }
	queue := input.QueueName + input.QueueUrl[strings.LastIndexByte(input.QueueUrl, '/')+1:]
	if input.QueueName+input.QueueUrl != "" {
		if operation != "ReceiveMessage" {
			c.order = append(c.order, operation+" "+queue)
		}
		if c.queues[queue] == nil && operation != "CreateQueue" {
			w.WriteHeader(http.StatusBadRequest)
			return answer(map[string]string{"__type": "com.amazonaws.sqs#QueueDoesNotExist"})
		}
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case operation == "GetCallerIdentity":
		fmt.Fprintf(w, "<R><GetCallerIdentityResult><Account>000000000000</Account><Arn>%s</Arn></GetCallerIdentityResult></R>", egressOperator)
	case operation == "ListRoles" && form.Get("Marker") == "":
		fmt.Fprint(w, "<ListRolesResponse><ListRolesResult><Roles><member><RoleId>AROAOTHERROLE001</RoleId><Arn>arn:aws:iam::000000000000:role/other</Arn></member></Roles><Marker>m</Marker></ListRolesResult></ListRolesResponse>")
	case operation == "ListRoles":
		fmt.Fprintf(w, "<ListRolesResponse><ListRolesResult><Roles><member><RoleId>AROATESTROLE0001</RoleId><Arn>%s</Arn></member></Roles></ListRolesResult></ListRolesResponse>", egressTestRole)
	case operation == "CreateQueue":
		if c.queues[queue] == nil {
			c.queues[queue] = map[string]string{}
		}
		maps.Copy(c.queues[queue], input.Attributes)
		return answer(map[string]string{"QueueUrl": "https://queue/000000000000/" + queue})
	case operation == "SetQueueAttributes":
		maps.Copy(c.queues[queue], input.Attributes)
	case operation == "ListQueues":
		urls := []string{}
		for name := range c.queues {
			if strings.HasPrefix(name, input.QueueNamePrefix) {
				urls = append(urls, "https://queue/000000000000/"+name)
			}
		}
		return answer(map[string]any{"QueueUrls": urls})
	case operation == "DeleteQueue":
		delete(c.queues, queue)
	case operation == "SendMessage":
		c.waiting[queue] = append(c.waiting[queue], map[string]any{"Body": input.MessageBody})
	case operation == "DeleteMessage":
	case operation == "ReceiveMessage":
		batch := c.waiting[queue]
		if delete(c.waiting, queue); len(batch) == 0 {
			c.mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			c.mu.Lock()
		}
		for _, message := range batch {
			if attributes, ok := message["Attributes"].(map[string]string); ok {
				maps.DeleteFunc(attributes, func(name, _ string) bool { return !slices.Contains(input.MessageSystemAttributeNames, name) })
			}
		}
		return answer(map[string]any{"Messages": batch})
	case strings.HasPrefix(operation, "GET /2015-03-31/functions/") && path.Base(r.URL.Path) == "versions":
		// Each page has one version.
		page, _ := strconv.Atoi(r.URL.Query().Get("Marker"))
		list := map[string]any{"Versions": []any{}}
		if roles := c.older[path.Base(path.Dir(r.URL.Path))]; page < len(roles) {
			list["Versions"] = []any{map[string]string{"Version": strconv.Itoa(page + 1), "Role": roles[page]}}
		}
		if c.endless || page+1 < len(c.older[path.Base(path.Dir(r.URL.Path))]) {
			list["NextMarker"] = strconv.Itoa(page + 1)
		}
		return answer(list)
	case strings.HasPrefix(operation, "GET /2015-03-31/functions/"):
		role := c.workers[path.Base(r.URL.Path)]
		if role == "" {
			return false
		}
		return answer(map[string]any{"Configuration": map[string]string{"Role": role}})
	case operation == "GET /":
		fmt.Fprint(w, "<ListAllMyBucketsResult><Buckets><Bucket><Name>reports</Name></Bucket>")
		for path := range c.buckets {
			fmt.Fprintf(w, "<Bucket><Name>%s</Name></Bucket>", path[1:])
		}
		fmt.Fprint(w, "</Buckets></ListAllMyBucketsResult>")
	case !strings.HasPrefix(bucket, egressName):
		return false
	case r.Method == http.MethodPut && r.URL.Query().Has("policy"):
		c.buckets["/"+bucket] = string(body)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && key == "":
		c.created = string(body)
		if _, found := c.buckets["/"+bucket]; found {
			w.WriteHeader(http.StatusConflict)
			return true
		}
		c.buckets["/"+bucket] = ""
	case r.Method == http.MethodGet && key == "":
		var names []string
		after, _ := hex.DecodeString(r.URL.Query().Get("continuation-token"))
		for _, path := range slices.Sorted(maps.Keys(c.objects)) {
			if name, ok := strings.CutPrefix(path, "/"+bucket+"/"); ok && name > string(after) {
				names = append(names, name)
			}
		}
		escaped := func(name string) string { return name }
		fmt.Fprint(w, "<ListBucketResult>")
		if r.URL.Query().Get("encoding-type") == "url" {
			escaped = url.QueryEscape
			fmt.Fprint(w, "<EncodingType>url</EncodingType>")
		}
		for i, name := range names {
			if i == 2 {
				fmt.Fprintf(w, "<NextContinuationToken>%x</NextContinuationToken>", names[1])
				break
			}
			fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", escaped(name))
		}
		if c.endless {
			fmt.Fprint(w, "<NextContinuationToken>again</NextContinuationToken>")
		}
		fmt.Fprint(w, "</ListBucketResult>")
	case r.Method == http.MethodDelete:
		delete(c.objects, path.Clean(r.URL.Path)) // as a server that resolves dot segments
		w.WriteHeader(http.StatusNoContent)
	default:
		return false // fakeEmulator stores and returns objects.
	}
	return true
}

func (c *egressCloud) locked(read func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	read()
}

func replyQueueName(sender, environment string) string {
	digest := sha256.Sum256([]byte(sender + "/" + environment))
	return egressName + "-" + hex.EncodeToString(digest[:])[:32]
}

const (
	testEnvironment = "0123456789abcdef0123456789abcdef"
	testRequest     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func testMessage(change func(map[string]any)) string {
	message := map[string]any{"id": testRequest, "environment": testEnvironment, "method": "GET", "url": "https://api.example.com/", "headers": [][2]string{}, "body": ""}
	if change != nil {
		change(message)
	}
	data, _ := json.Marshal(message)
	return string(data)
}

func parsedMessage(t *testing.T, message string) (request functionRequest) {
	t.Helper()
	if err := json.Unmarshal([]byte(message), &request); err != nil {
		t.Fatal(err)
	}
	return request
}

// deliver puts a message of a sender in the queue, as SQS records it.
func (c *egressCloud) deliver(sender, message string) {
	c.deliverSent(sender, message, time.Now(), time.Now())
}

func (c *egressCloud) deliverSent(sender, message string, sent, received time.Time) {
	c.locked(func() {
		c.waiting[egressName] = append(c.waiting[egressName], map[string]any{"Body": message, "ReceiptHandle": "h", "Attributes": map[string]string{"SenderId": sender, "SentTimestamp": strconv.FormatInt(sent.UnixMilli(), 10), "ApproximateFirstReceiveTimestamp": strconv.FormatInt(received.UnixMilli(), 10)}})
	})
}

func (c *egressCloud) reply(sender, environment string) functionReply {
	c.t.Helper()
	var reply functionReply
	name := replyQueueName(sender, environment)
	eventually(c.t, "a reply", func() bool {
		found := false
		c.locked(func() {
			if messages := c.waiting[name]; len(messages) > 0 {
				found = json.Unmarshal([]byte(messages[0]["Body"].(string)), &reply) == nil
				c.waiting[name] = messages[1:]
			}
		})
		return found
	})
	return reply
}

type testOwner struct {
	calls    chan []string
	sessions chan string // the role sessions of StartBuild
}

func (o testOwner) serve(ctx context.Context, region, role, service, target string, body []byte) (int, map[string]string, []byte) {
	o.calls <- []string{region, role, service, target, string(body)}
	headers := map[string]string{"X-Amzn-RequestId": "r", "Content-Type": "application/x-amz-json-1.1"}
	if target == buildTarget+"ListBuilds" {
		delete(headers, "Content-Type")
	}
	if target == buildTarget+"StartBuild" && o.sessions != nil {
		o.sessions <- catalog.RoleSession(ctx)
	}
	return http.StatusOK, headers, []byte(`{"build":{}}`)
}

// egressRoutes starts the worker of us-east-1 for api.example.com.
func egressRoutes(t *testing.T, c *egressCloud, upstream http.Handler, owners map[string]functionServer) *functionEgress {
	t.Helper()
	server := httptest.NewTLSServer(upstream)
	t.Cleanup(server.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	routes := provisioningRoutes(t, c.fakeEmulator)
	if err := routes.SelectFunctionHosts([]string{"api.example.com=" + server.URL}, ca); err != nil {
		t.Fatal(err)
	}
	routes.calls = newRoleCalls(routes.emulator, owners)
	routes.serveFunctions()
	egress := routes.provisioner.egress
	if err := egress.open(t.Context(), "us-east-1"); err != nil {
		t.Fatal(err)
	}
	return egress
}

func TestFunctionEgressSendsASelectedRequest(t *testing.T) {
	c := newEgressCloud(t)
	type sent struct {
		method, target, host, body string
		header                     http.Header
		order                      []string
	}
	received := make(chan sent, 4)
	egressRoutes(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		one := sent{method: r.Method, target: r.RequestURI, host: r.Host, body: string(body), header: r.Header}
		c.locked(func() { one.order = slices.Clone(c.order) })
		received <- one
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.Header().Set("Location", "https://api.example.com/elsewhere")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("\x1f\x8bbytes"))
	}), nil)
	c.deliver(egressTestSender, testMessage(func(m map[string]any) {
		m["method"], m["url"] = "PATCH", "https://api.example.com/a%2Fb/../c?q=%20x"
		m["headers"] = [][2]string{{"authorization", "Bearer secret"}, {"x-multi", "1"}, {"X-Multi", "2"}, {"Host", "other.example.com"}, {"Connection", "x-multi"}, {"Transfer-Encoding", "chunked"}, {"Content-Length", "99"}, {"Proxy-Authorization", "p"}}
		m["body"] = base64.StdEncoding.EncodeToString([]byte("hello"))
	}))
	reply := c.reply(egressTestSender, testEnvironment)
	got := <-received
	if got.method != "PATCH" || got.target != "/a%2Fb/../c?q=%20x" || !strings.HasPrefix(got.host, "127.0.0.1:") || got.body != "hello" {
		t.Errorf("sent %+v", got)
	}
	if want := (http.Header{"Authorization": {"Bearer secret"}, "X-Multi": {"1", "2"}, "Content-Length": {"5"}}); !reflect.DeepEqual(got.header, want) {
		t.Errorf("sent headers %v", got.header)
	}
	want := functionReply{ID: testRequest, Status: 302, Reason: "Found", Body: []byte("\x1f\x8bbytes"), Headers: [][2]string{{"content-encoding", "gzip"}, {"content-length", "7"}, {"location", "https://api.example.com/elsewhere"}, {"set-cookie", "a=1"}, {"set-cookie", "b=2"}}}
	reply.Headers = slices.DeleteFunc(reply.Headers, func(header [2]string) bool { return header[0] == "date" })
	if !reflect.DeepEqual(reply, want) {
		t.Errorf("reply %+v", reply)
	}
	if len(received) != 0 {
		t.Error("the redirect was followed")
	}
	// The request is gone and its answer has a place before the host sees it.
	name := replyQueueName(egressTestSender, testEnvironment)
	if last := got.order[len(got.order)-2:]; !slices.Equal(last, []string{"DeleteMessage " + egressName, "CreateQueue " + name}) {
		t.Errorf("order %v", got.order)
	}
	// Go adds no name of its own, and keeps the name that a function gives.
	c.deliver(egressTestSender, testMessage(func(m map[string]any) { m["headers"] = [][2]string{{"user-agent", "node"}} }))
	c.reply(egressTestSender, testEnvironment)
	if agent := (<-received).header["User-Agent"]; !slices.Equal(agent, []string{"node"}) {
		t.Errorf("user agent %v", agent)
	}
	c.locked(func() {
		created := 0
		for _, step := range c.order {
			if step == "CreateQueue "+name {
				created++
			}
		}
		if created != 1 {
			t.Errorf("one environment got %d queues", created)
		}
	})
}

func TestFunctionEgressIsolatesFunctions(t *testing.T) {
	c := newEgressCloud(t)
	egressRoutes(t, c, http.NotFoundHandler(), nil)
	other := "AROATESTROLE0001:reports-import"
	c.deliver(egressTestSender, testMessage(nil))
	c.deliver(other, testMessage(nil))
	for _, sender := range []string{egressTestSender, other} {
		if reply := c.reply(sender, testEnvironment); reply.Status != http.StatusNotFound {
			t.Errorf("%s: %+v", sender, reply)
		}
	}
	type document struct{ Statement []map[string]any }
	parse := func(text string) (policy document) {
		if err := json.Unmarshal([]byte(text), &policy); err != nil {
			t.Fatalf("%v in %q", err, text)
		}
		return policy
	}
	c.locked(func() {
		name := replyQueueName(egressTestSender, testEnvironment)
		arn := "arn:aws:sqs:us-east-1:000000000000:" + name
		others := map[string]any{"ArnNotEquals": map[string]any{"aws:PrincipalArn": egressOperator}}
		if got, want := parse(c.queues[name]["Policy"]).Statement, []map[string]any{
			{"Effect": "Allow", "Principal": map[string]any{"AWS": egressTestARN}, "Action": "sqs:ReceiveMessage", "Resource": arn},
			{"Effect": "Deny", "NotPrincipal": map[string]any{"AWS": []any{egressTestARN, egressOperator}}, "Action": "sqs:*", "Resource": arn},
			{"Effect": "Deny", "Principal": "*", "NotAction": "sqs:ReceiveMessage", "Resource": arn, "Condition": others},
		}; !reflect.DeepEqual(got, want) {
			t.Errorf("reply queue policy %v", got)
		}
		if a := c.queues[name]; a["MessageRetentionPeriod"] != "60" || a["VisibilityTimeout"] != "43200" {
			t.Errorf("reply queue %v", a)
		}
		bucket := "arn:aws:s3:::" + egressTestBucket[1:]
		local := map[string]any{"StringEquals": map[string]any{"aws:PrincipalAccount": "000000000000"}}
		written, read := bucket+"/${aws:userid}/*/request", []any{bucket + "/${aws:userid}/*/response", bucket + "/hosts.json"}
		if got, want := parse(c.buckets[egressTestBucket]).Statement, []map[string]any{
			{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": written, "Condition": local},
			{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": read, "Condition": local},
			{"Effect": "Deny", "Principal": "*", "Action": "s3:*", "NotResource": append([]any{written}, read...), "Condition": others},
			{"Effect": "Deny", "Principal": "*", "NotAction": "s3:PutObject", "Resource": written, "Condition": others},
			{"Effect": "Deny", "Principal": "*", "NotAction": "s3:GetObject", "Resource": read, "Condition": others},
		}; !reflect.DeepEqual(got, want) {
			t.Errorf("bucket policy %v", got)
		}
		requests := "arn:aws:sqs:us-east-1:000000000000:tenka-egress"
		if got, want := parse(c.queues[egressName]["Policy"]).Statement, []map[string]any{
			{"Effect": "Allow", "Principal": "*", "Action": "sqs:SendMessage", "Resource": requests, "Condition": local},
			{"Effect": "Deny", "Principal": "*", "NotAction": "sqs:SendMessage", "Resource": requests, "Condition": others},
		}; !reflect.DeepEqual(got, want) || c.queues[egressName]["MessageRetentionPeriod"] != "60" {
			t.Errorf("request queue %v", c.queues[egressName])
		}
	})
}

func TestFunctionEgressRefuses(t *testing.T) {
	c := newEgressCloud(t)
	var calls atomic.Int32
	egress := egressRoutes(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write(bytes.Repeat([]byte("x"), egressBodyLimit+1))
	}), nil)
	for name, test := range map[string]struct {
		change  func(map[string]any)
		refused string
	}{
		"another host":     {func(m map[string]any) { m["url"] = "https://www.example.com/" }, "unknown_service"},
		"a subdomain":      {func(m map[string]any) { m["url"] = "https://a.api.example.com/" }, "unknown_service"},
		"another port":     {func(m map[string]any) { m["url"] = "https://api.example.com:8443/" }, "unknown_service"},
		"plain HTTP":       {func(m map[string]any) { m["url"] = "http://api.example.com/" }, "unknown_service"},
		"a user":           {func(m map[string]any) { m["url"] = "https://u:p@api.example.com/" }, "unknown_service"},
		"no URL":           {func(m map[string]any) { m["url"] = "https://%zz/" }, "unknown_service"},
		"the address":      {func(m map[string]any) { m["url"] = "https://" + egress.hosts["api.example.com"].address + "/" }, "unknown_service"},
		"an AWS service":   {func(m map[string]any) { m["url"] = "https://codebuild.us-east-1.amazonaws.com/" }, "unknown_service"},
		"a tunnel":         {func(m map[string]any) { m["method"] = "CONNECT" }, "failed"},
		"an invalid name":  {func(m map[string]any) { m["headers"] = [][2]string{{"a b", "1"}} }, "failed"},
		"a missing body":   {func(m map[string]any) { m["stored"] = true }, "failed"},
		"another function": {func(m map[string]any) { m["stored"], m["id"] = true, "../"+testRequest[3:] }, ""},
		"no environment":   {func(m map[string]any) { m["environment"] = "" }, ""},
	} {
		if test.refused == "" {
			if stored := egress.answer("us-east-1", egressTestSender, time.Now(), parsedMessage(t, testMessage(test.change))); stored != "" {
				t.Errorf("%s: answered", name)
			}
			continue
		}
		c.deliver(egressTestSender, testMessage(test.change))
		if got := c.reply(egressTestSender, testEnvironment); got.Refused != test.refused || got.Status != 0 || strings.Contains(got.Detail, "p@") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	pages := c.called("ListRoles")
	for _, sender := range []string{"", "AIDATESTUSER0001", "AROATESTROLE0001", "AROATESTROLE0001:a/b", "AROATESTROLE0001:" + egressTestSender, "AROAUNKNOWNROLE1:a.b"} {
		egress.answer("us-east-1", sender, time.Now(), parsedMessage(t, testMessage(nil)))
	}
	if c.called("ListRoles") != pages {
		t.Error("a role was looked up for a sender that cannot be a function")
	}
	egress.answer("us-east-1", "AROAUNKNOWNROLE1:x", time.Now(), parsedMessage(t, testMessage(nil)))
	if pages = c.called("ListRoles") - pages; pages != 2 {
		t.Errorf("an unknown role took %d pages", pages)
	}
	if calls.Load() != 0 {
		t.Fatalf("%d refused requests were sent", calls.Load())
	}
	c.deliver(egressTestSender, testMessage(nil))
	if reply := c.reply(egressTestSender, testEnvironment); reply.Refused != "failed" || !strings.Contains(reply.Detail, "the response of api.example.com has more than 6 MiB") {
		t.Errorf("a large response: %+v", reply)
	}
	c.locked(func() {
		for name, messages := range c.waiting {
			if len(messages) != 0 {
				t.Errorf("%s has %d messages", name, len(messages))
			}
		}
	})
}

// Every session of the account can send a message. Only a function gets out, and
// a session that may do less than its role cannot take the name of one.
func TestFunctionEgressServesFunctionsOnly(t *testing.T) {
	c, routes, owner, _ := roleFront(t)
	c.allowed["codebuild:StartBuild arn:aws:codebuild:us-east-1:000000000000:project/archive"] = true
	const other = "arn:aws:iam::000000000000:role/other"
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := routes.SelectFunctionHosts([]string{"api.example.com=" + server.URL}, ca); err != nil {
		t.Fatal(err)
	}
	routes.serveFunctions()
	egress := routes.provisioner.egress
	if err := egress.open(t.Context(), "us-east-1"); err != nil {
		t.Fatal(err)
	}
	messages := []string{testMessage(nil), testMessage(func(m map[string]any) {
		m["method"], m["url"], m["body"] = "POST", "https://codebuild.us-east-1.amazonaws.com/", base64.StdEncoding.EncodeToString([]byte(`{"projectName":"archive"}`))
		m["headers"] = [][2]string{{"x-amz-target", buildTarget + "StartBuild"}}
	})}
	now := time.Now()
	limit := func(name string, end time.Time) {
		t.Helper()
		if !routes.roles.remember([]byte("Action=AssumeRole&Version=2011-06-15&RoleArn=r&RoleSessionName=s&Policy=x"), issuedSession("ASIA"+strings.ToUpper(name), "AROATESTROLE0001:"+name, end), false, now.Add(-time.Hour)) {
			t.Fatal("no session")
		}
	}
	ended := now.Add(-10 * time.Minute)
	limit("reports-import", now.Add(time.Hour))
	limit("tides", ended)
	c.locked(func() {
		c.workers["tides"] = egressTestRole
		c.workers["ledger"], c.older["ledger"] = other, []string{other, other}
		c.workers["published"], c.older["published"] = other, []string{other, other, egressTestRole}
	})
	for name, test := range map[string]struct {
		function string
		sent     time.Time
		served   bool
	}{
		"a function":                              {"reports-export", now, true},
		"a published version":                     {"published", now, true},
		"no function":                             {"narrow", now, false},
		"another role":                            {"ledger", now, false},
		"a limited session":                       {"reports-import", now, false},
		"a late message of a limited one":         {"tides", ended.Add(-time.Minute), false},
		"a message stamped after a limited one":   {"tides", ended.Add(time.Millisecond), false},
		"a function a minute after a limited one": {"tides", ended.Add(egressPatience + time.Millisecond), true},
		"a message without a sending time":        {"tides", time.UnixMilli(0), false},
	} {
		sender := "AROATESTROLE0001:" + test.function
		for _, message := range messages {
			if test.function == "narrow" || test.function == "ledger" {
				egress.answer("us-east-1", sender, test.sent, parsedMessage(t, message))
				c.locked(func() {
					if c.queues[replyQueueName(sender, testEnvironment)] != nil {
						t.Errorf("%s: got a queue of replies", name)
					}
				})
				continue
			}
			c.deliverSent(sender, message, test.sent, test.sent)
			if reply := c.reply(sender, testEnvironment); (reply.Status == http.StatusOK) != test.served || !test.served && (reply.Refused != "failed" || !strings.Contains(reply.Detail, "policies, tags or MFA")) {
				t.Errorf("%s: %+v", name, reply)
			}
		}
		want := 0
		if test.served {
			want = 1
		}
		if got := calls.Swap(0); len(owner.calls) != want || got != int32(want) {
			t.Errorf("%s: the owner got %d requests, and the host %d", name, len(owner.calls), got)
		}
		for len(owner.calls) != 0 {
			<-owner.calls
		}
	}
	c.locked(func() { c.endless = true })
	egress.answer("us-east-1", "AROATESTROLE0001:ledger", time.Now(), parsedMessage(t, messages[0]))
	if pages := c.called("GET /2015-03-31/functions/ledger/versions"); pages != 2*len(messages)+egressVersionPages {
		t.Errorf("%d pages of versions", pages)
	}
}

// Without a way to answer, or if the request could run twice, nothing is sent.
func TestFunctionEgressSendsAtMostOnce(t *testing.T) {
	c := newEgressCloud(t)
	var calls atomic.Int32
	egress := egressRoutes(t, c, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }), nil)
	c.locked(func() { c.status["DeleteMessage"] = http.StatusInternalServerError })
	c.deliver(egressTestSender, testMessage(nil))
	eventually(t, "a delivery", func() bool { return c.called("DeleteMessage") > 0 })
	time.Sleep(50 * time.Millisecond)
	c.locked(func() {
		if c.queues[replyQueueName(egressTestSender, testEnvironment)] != nil {
			t.Error("a message that stays in the queue was used")
		}
		delete(c.status, "DeleteMessage")
		c.status["CreateQueue"] = http.StatusInternalServerError
	})
	egress.answer("us-east-1", egressTestSender, time.Now(), parsedMessage(t, testMessage(nil)))
	c.locked(func() { delete(c.status, "CreateQueue") })
	c.deliver(egressTestSender, testMessage(func(m map[string]any) { m["id"] = strings.Repeat("b", 32) }))
	if reply := c.reply(egressTestSender, testEnvironment); reply.ID != strings.Repeat("b", 32) || calls.Load() != 1 {
		t.Errorf("%d requests were sent, last reply %+v", calls.Load(), reply)
	}
}

// A question of a stand-in can wait behind other requests. The function still
// gets the answer in time, and never misses a result that is there.
func TestAQuestionAboutAnImageThatWaited(t *testing.T) {
	var unknown queuedMessage
	if unknown.Attributes.SentTimestamp = "1766500000000"; unknown.waited() != 0 {
		t.Errorf("without the time of the receipt: %v", unknown.waited())
	}
	c := newEgressCloud(t)
	egress := egressRoutes(t, c, http.NotFoundHandler(), nil)
	for name, test := range map[string]struct {
		waited      time.Duration
		ahead       time.Duration // the clock of the emulator
		ended       bool
		least, most time.Duration
		want        string
	}{
		"most of the time": {imageAnswerTime - time.Second, 0, false, 800 * time.Millisecond, 10 * time.Second, `{"running":true}`},
		"a slow clock":     {imageAnswerTime - time.Second, -time.Minute, false, 800 * time.Millisecond, 10 * time.Second, `{"running":true}`},
		"a fast clock":     {imageAnswerTime - time.Second, time.Minute, false, 800 * time.Millisecond, 10 * time.Second, `{"running":true}`},
		"all the time":     {imageAnswerTime + time.Second, 0, false, 0, 10 * time.Second, `{"running":true}`},
		"a result":         {imageAnswerTime + time.Second, 0, true, 0, 10 * time.Second, `{"payload":"high tide"}`},
	} {
		for range 10 {
			call := &imageCall{done: make(chan struct{}), taken: make(chan struct{}), answer: imageAnswer{Payload: []byte(`"high tide"`)}}
			if test.ended {
				close(call.done)
			}
			egress.images = &FunctionContainers{ctx: t.Context(), slots: make(chan struct{}, 1), change: make(chan struct{}), calls: map[string]*imageCall{"us-east-1 AROATESTROLE0001 reports-export event-1": call}}
			begun := time.Now()
			c.deliverSent(egressTestSender, testMessage(func(m map[string]any) {
				m["method"], m["url"], m["body"] = "POST", "https://"+provision.ImageHost+"/wait", []byte(`{"id":"event-1"}`)
			}), begun.Add(test.ahead-test.waited), begun.Add(test.ahead))
			reply := c.reply(egressTestSender, testEnvironment)
			took := time.Since(begun)
			if took < test.least || took > test.most || string(reply.Body) != test.want {
				t.Fatalf("%s: %s after %v: %+v", name, reply.Body, took, reply)
			}
			if !test.ended {
				break
			}
		}
	}
}

func TestFunctionEgressReportsUnreachableHosts(t *testing.T) {
	c := newEgressCloud(t)
	egress := egressRoutes(t, c, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }), nil)
	request := functionRequest{Method: "GET", URL: "https://api.example.com/?key=secret"}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if reply := egress.send(ctx, "us-east-1", "", roleCaller{}, request); reply.Refused != "timed_out" || !strings.Contains(reply.Detail, "api.example.com did not answer in time") {
		t.Errorf("a slow host: %+v", reply)
	}
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	untrusted.Close()
	egress.hosts["api.example.com"] = functionHost{untrusted.Listener.Addr().String(), egress.hosts["api.example.com"].transport}
	if reply := egress.send(t.Context(), "us-east-1", "", roleCaller{}, request); reply.Refused != "failed" || !strings.HasPrefix(reply.Detail, "TenkaCloud Simulator: cannot reach api.example.com: ") || strings.Contains(reply.Detail, "secret") {
		t.Errorf("an unreachable host: %+v", reply)
	}
}

func TestFunctionEgressStoresLargeBodies(t *testing.T) {
	c := newEgressCloud(t)
	egress := egressRoutes(t, c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.locked(func() {
			for path := range c.objects {
				if strings.HasSuffix(path, "/request") {
					t.Error("the request body is still in the bucket")
				}
			}
		})
		_, _ = io.Copy(w, r.Body)
	}), nil)
	egress.patience = 50 * time.Millisecond
	folder := egressTestBucket + "/" + egressTestSender + "/" + testRequest
	large := strings.Repeat("0123456789", 100_000)
	c.locked(func() { c.objects[folder+"/request"] = large })
	c.deliver(egressTestSender, testMessage(func(m map[string]any) { m["method"], m["stored"] = "POST", true }))
	reply := c.reply(egressTestSender, testEnvironment)
	if !reply.Stored || len(reply.Body) != 0 || reply.Status != http.StatusOK {
		t.Errorf("reply %+v", reply)
	}
	c.locked(func() {
		if c.objects[folder+"/response"] != large {
			t.Error("the response body is not in the function's folder")
		}
	})
	eventually(t, "the deletion", func() (gone bool) {
		c.locked(func() { _, found := c.objects[folder+"/response"]; gone = !found })
		return gone
	})
	// A body that stays in the bucket is not sent.
	c.locked(func() {
		c.objects[folder+"/request"], c.status["DELETE "+folder+"/request"] = "x", http.StatusForbidden
	})
	c.deliver(egressTestSender, testMessage(func(m map[string]any) { m["method"], m["stored"] = "POST", true }))
	if reply := c.reply(egressTestSender, testEnvironment); reply.Refused != "failed" || !strings.HasSuffix(reply.Detail, "cannot read the request body") {
		t.Errorf("a body that cannot be deleted: %+v", reply)
	}
}

func TestFunctionEgressPreparesARegionOnce(t *testing.T) {
	c := newEgressCloud(t)
	leftover := egressTestBucket + "/" + egressTestSender + "/" + testRequest + "/request"
	c.objects[leftover], c.objects["/reports/data"] = "client_secret=x", "kept"
	egress := egressRoutes(t, c, http.NotFoundHandler(), map[string]functionServer{"codebuild": testOwner{}})
	if err := egress.open(t.Context(), "us-east-1"); err != nil {
		t.Fatal(err)
	}
	c.locked(func() {
		if _, found := c.objects[leftover]; found || c.objects["/reports/data"] != "kept" {
			t.Errorf("objects after the start %v", c.objects)
		}
		if got := c.objects[egressTestBucket+"/hosts.json"]; got != `["api.example.com","codebuild.ap-northeast-1.amazonaws.com","codebuild.eu-west-1.amazonaws.com","codebuild.us-east-1.amazonaws.com","codebuild.us-west-2.amazonaws.com"]` {
			t.Errorf("hosts %s", got)
		}
		if c.created != "" {
			t.Errorf("us-east-1 has the location %q", c.created)
		}
		// Another start of a stack must not remove a body in use.
		c.objects[leftover] = "in use"
	})
	if err := egress.open(t.Context(), "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := egress.open(t.Context(), "eu-west-1"); err != nil {
		t.Fatal(err)
	}
	c.locked(func() {
		if c.objects[leftover] != "in use" {
			t.Error("a second start removed a body")
		}
		if !strings.Contains(c.created, "<LocationConstraint>eu-west-1</LocationConstraint>") {
			t.Errorf("eu-west-1 has the location %q", c.created)
		}
	})
	egress.close()
	c.locked(func() {
		for _, region := range []string{"us-east-1", "eu-west-1"} {
			if got := c.objects["/tenka-egress-000000000000-"+region+"/hosts.json"]; got != "[]" {
				t.Errorf("%s lists %s after the end", region, got)
			}
		}
	})
	for operation, what := range map[string]string{"GetCallerIdentity": "account", "PUT " + egressTestBucket: "bucket", "CreateQueue": "queue", "SetQueueAttributes": "queue policy", "PUT " + egressTestBucket + "/hosts.json": "list of hosts"} {
		c := newEgressCloud(t)
		c.status[operation] = http.StatusForbidden
		fresh := &functionEgress{emulator: provisioningRoutes(t, c.fakeEmulator).emulator, calls: &roleCalls{}, regions: map[string]bool{}, replies: map[string]replyQueue{}}
		if err := fresh.open(t.Context(), "us-east-1"); err == nil || !strings.Contains(err.Error(), "the "+what+" for") || len(fresh.regions) != 0 {
			t.Errorf("%s: %v", operation, err)
		}
	}
}

// A function chooses the keys in its folder. The operator's deletions must
// not follow them to another bucket.
func TestFunctionEgressSweepsOnlyItsOwnNames(t *testing.T) {
	c := newEgressCloud(t)
	folder := egressTestBucket + "/" + egressTestSender + "/"
	leftovers := []string{folder + testRequest + "/request", folder + testRequest + "/response", egressTestBucket + "/AROAZTESTROLE001:last/" + testRequest + "/request"}
	kept := []string{"/other-bucket/x", "/other-bucket/" + testRequest + "/request", egressTestBucket + "/../other-bucket/x", folder + "../../other-bucket/x", folder + "../../other-bucket/" + testRequest + "/request",
		folder + "./x/request", folder + "/request", folder + "\x01/request", folder + testRequest + "/request/x", folder + testRequest + "/other", egressTestBucket + "/note"}
	for _, key := range slices.Concat(leftovers, kept) {
		c.objects[key] = "data"
	}
	egress := egressRoutes(t, c, http.NotFoundHandler(), nil)
	c.locked(func() {
		for _, key := range leftovers {
			if c.objects[key] != "" {
				t.Errorf("%q is left", key)
			}
		}
		for _, key := range kept {
			if c.objects[key] == "" {
				t.Errorf("%q was deleted", key)
			}
		}
		c.endless = true
	})
	if err := egress.open(t.Context(), "eu-west-1"); err == nil {
		t.Error("a list without an end was accepted")
	}
}

func TestNoIdentitySignsADotSegment(t *testing.T) {
	c := newEgressCloud(t)
	emulator := provisioningRoutes(t, c.fakeEmulator).emulator
	requests := func() (count int) {
		c.locked(func() { count = len(c.calls) })
		return count
	}
	before := requests()
	for _, path := range []string{"/bucket/../other/x", "/bucket/a/../../other/x", "/bucket/./x", "/bucket/x/..", "/..", "."} {
		for _, service := range []string{"s3", "lambda"} {
			if _, _, err := emulator.rest(t.Context(), "us-east-1", service, http.MethodDelete, path, nil, nil); err == nil {
				t.Errorf("%s signed %q", service, path)
			}
			if _, err := emulator.signed(t.Context(), signer{"ASIAROLE", "secret", "token"}, "us-east-1", service, http.MethodGet, path, nil, nil); err == nil {
				t.Errorf("a role signed %q for %s", path, service)
			}
		}
	}
	// A user pool names its trigger.
	if _, _, err := (emulatorPools{emulator}).Trigger(t.Context(), "arn:aws:lambda:us-east-1:000000000000:function:a/../b", nil); err == nil {
		t.Error("a trigger left its path")
	}
	if sent := requests() - before; sent != 0 {
		t.Errorf("%d requests were sent", sent)
	}
	for _, path := range []string{"/tenka-egress-x/a..b/...", "/tenka-egress-x/..a//b."} {
		if _, status, err := emulator.rest(t.Context(), "us-east-1", "s3", http.MethodDelete, path, nil, nil); err != nil || status != http.StatusNoContent {
			t.Errorf("%q: %d %v", path, status, err)
		}
	}
}

func TestFunctionEgressAnswersWhileItStops(t *testing.T) {
	c := newEgressCloud(t)
	reached := make(chan struct{})
	egress := egressRoutes(t, c, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(reached)
		<-r.Context().Done()
	}), nil)
	c.deliver(egressTestSender, testMessage(nil))
	<-reached
	egress.stop()
	if reply := c.reply(egressTestSender, testEnvironment); reply.Refused != "timed_out" {
		t.Errorf("reply %+v", reply)
	}
}

func TestFunctionEgressResumesAfterARestart(t *testing.T) {
	c := newEgressCloud(t)
	c.buckets[egressTestBucket] = ""
	c.buckets["/tenka-egress-000000000000-made-up"] = "" // A role can create this one.
	c.queues["tenka-egress-old"] = map[string]string{}
	c.status["GET /"] = http.StatusServiceUnavailable
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	routes := provisioningRoutes(t, c.fakeEmulator)
	if err := routes.SelectFunctionHosts([]string{"api.example.com=direct"}, ""); err != nil {
		t.Fatal(err)
	}
	routes.ServeOwned(http.NotFoundHandler(), "secret")
	eventually(t, "the first look", func() bool { return c.called("GET /") > 0 })
	c.locked(func() { delete(c.status, "GET /") })
	c.deliver(egressTestSender, testMessage(func(m map[string]any) { m["url"] = "https://www.example.com/" }))
	if reply := c.reply(egressTestSender, testEnvironment); reply.Refused != "unknown_service" {
		t.Errorf("reply %+v", reply)
	}
	egress := routes.provisioner.egress
	egress.mu.Lock()
	if len(egress.regions) != 1 {
		t.Errorf("resumed %v", egress.regions)
	}
	for key, queue := range egress.replies {
		if strings.HasSuffix(queue.url, "/tenka-egress-old") {
			queue.used = time.Now().Add(-egressIdle - time.Second)
			egress.replies[key] = queue
		}
	}
	egress.mu.Unlock()
	eventually(t, "the end of the idle queue", func() (gone bool) {
		c.locked(func() { gone = c.queues["tenka-egress-old"] == nil })
		return gone
	})
	c.locked(func() {
		if c.queues[replyQueueName(egressTestSender, testEnvironment)] == nil {
			t.Error("a queue in use was deleted")
		}
	})
}

func TestFunctionsUseTenkasServicesWithTheirRole(t *testing.T) {
	c := newEgressCloud(t)
	const project = "arn:aws:codebuild:eu-west-1:000000000000:project/"
	c.allowed["codebuild:StartBuild "+project+"archive"] = true
	owner := testOwner{calls: make(chan []string, 16)}
	egressRoutes(t, c, http.NotFoundHandler(), map[string]functionServer{"codebuild": owner})
	method, address := "POST", "https://codebuild.eu-west-1.amazonaws.com/"
	call := func(operation, body string) functionReply {
		c.deliver(egressTestSender, testMessage(func(m map[string]any) {
			m["method"], m["url"], m["body"] = method, address, base64.StdEncoding.EncodeToString([]byte(body))
			m["headers"] = [][2]string{{"x-amz-target", operation}}
		}))
		return c.reply(egressTestSender, testEnvironment)
	}
	reply := call("CodeBuild_20161006.StartBuild", `{"projectName":"archive"}`)
	if reply.Status != http.StatusOK || string(reply.Body) != `{"build":{}}` || !reflect.DeepEqual(reply.Headers, [][2]string{{"content-type", "application/x-amz-json-1.1"}, {"x-amzn-requestid", "r"}}) {
		t.Errorf("reply %+v", reply)
	}
	if got, want := <-owner.calls, []string{"eu-west-1", egressTestRole, "codebuild", "CodeBuild_20161006.StartBuild", `{"projectName":"archive"}`}; !slices.Equal(got, want) {
		t.Errorf("the owner got %q", got)
	}
	reply = call("CodeBuild_20161006.StartBuild", `{"projectName":"other"}`)
	if reply.Status != http.StatusBadRequest || !strings.Contains(string(reply.Body), "User: "+egressTestARN+" is not authorized to perform: codebuild:StartBuild on resource: "+project+"other") {
		t.Errorf("another project: %d %s", reply.Status, reply.Body)
	}
	method = "GET"
	if reply := call("CodeBuild_20161006.StartBuild", `{"projectName":"archive"}`); !strings.Contains(string(reply.Body), "UnknownOperationException") {
		t.Errorf("a GET request: %+v", reply)
	}
	method, address = "POST", "https://codebuild.eu-west-9.amazonaws.com/"
	if reply := call("CodeBuild_20161006.StartBuild", `{"projectName":"archive"}`); reply.Refused != "unknown_service" {
		t.Errorf("a Region without a simulator: %+v", reply)
	}
	if len(owner.calls) != 0 {
		t.Errorf("the owner served a refused request: %q", <-owner.calls)
	}
}

func TestTenkaEvaluatesTheConditionsForAFunction(t *testing.T) {
	const publish, refused = "cloudwatch:PutMetricData", " is not authorized to perform: %s because no identity-based policy allows the %s action"
	const secure = `{"Bool":{"aws:SecureTransport":"true"}}`
	policy := onePolicy(allowIf("cognito-idp:AdminDisableUser", "*", `{"Null":{"aws:ResourceTag/shelf":"true"}}`),
		allowIf("cognito-idp:AdminEnableUser", "*", secure), strings.Replace(allowIf("cognito-idp:AdminEnableUser", readerPool, secure), "Allow", "Deny", 1),
		allowIf(publish, "*", `{"StringEquals":{"cloudwatch:namespace":"Library/Loans"}}`), allowIf("lambda:InvokeFunction", "*", secure),
		strings.Replace(allowIf("cognito-idp:AdminGetUser", readerPool, secure), `"Resource"`, `"NotResource"`, 1),
		allowIf("cognito-idp:ListGroups", "arn:aws:cognito-idp:us-east-1:000000000000:userpool:?", secure), allowIf("cognito-idp:AdminUserGlobalSignOut", "*", `{"StringEquals":{"aws:ResourceAccount":"000000000000"}}`),
		allowIf("cloudformation:ListStacks", "*", `{"StringEquals":{"aws:RequestedRegion":"us-east-1"}}`))
	disable, invoke := neededPermission{"cognito-idp:AdminDisableUser", readerPool}, neededPermission{"lambda:InvokeFunction", "arn:aws:lambda:us-east-1:000000000000:function:loans"}
	metric := `"url":"https://monitoring.us-east-1.amazonaws.com/","scope":"us-east-1/monitoring","headers":[["x-amz-target","PutMetricData"]]`
	reader := `"url":"https://cognito-idp.us-east-1.amazonaws.com/","headers":[["content-type","application/x-amz-json-1.1"],["x-amz-target","AWSCognitoIdentityProviderService.AdminDisableUser"]],"scope":`
	for name, tc := range map[string]struct {
		request, body string
		need          neededPermission
		who           string // the session that the refusal names, if it is not the function's
		status        int
	}{
		"a tag that a resource lacks":            {reader + `"us-east-1/cognito-idp"`, `{"Username":"reader"}`, disable, "", http.StatusOK},
		"another resource than that of a denial": {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminEnableUser", readerPool + "s"}, "", http.StatusOK},
		// A function can say this about a request for the resource of the denial.
		"every resource beside a denial of one":                {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminEnableUser", "*"}, "", 0},
		"every user pool beside a denial of one":               {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminEnableUser", "arn:aws:cognito-idp:us-east-1:000000000000:userpool:*"}, "", 0},
		"no resource beside a denial of one":                   {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminEnableUser", ""}, "", 0},
		"everything, for a permission that leaves one out":     {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminGetUser", "*"}, "", 0},
		"another one, for a permission that leaves one out":    {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminGetUser", readerPool + "s"}, "", http.StatusOK},
		"a pattern that takes one more character":              {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:ListGroups", "arn:aws:cognito-idp:us-east-1:000000000000:userpool:*"}, "", 0},
		"everything, for a permission in one account":          {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminUserGlobalSignOut", "*"}, "", 0},
		"nothing, for a permission in one account":             {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminUserGlobalSignOut", ""}, "", 0},
		"one, for a permission in one account":                 {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminUserGlobalSignOut", readerPool}, "", http.StatusOK},
		"one of another account":                               {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminUserGlobalSignOut", strings.Replace(readerPool, "000000000000", "111111111111", 1)}, "", 0},
		"every user pool, for a tag that some lack":            {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminDisableUser", "arn:aws:cognito-idp:us-east-1:000000000000:userpool:*"}, "", 0},
		"the namespace of a metric":                            {metric, `{"Namespace":"Library/Loans"}`, neededPermission{publish, ""}, "", http.StatusOK},
		"another namespace":                                    {metric, `{"Namespace":"Library/Films"}`, neededPermission{publish, ""}, "", 0},
		"another namespace for a reader of forms":              {metric, `{"Namespace":"Library/Loans","x":"&Action=PutMetricData&Namespace=Library/Films&y="}`, neededPermission{publish, ""}, "", 0},
		"another namespace beside the operation of the header": {metric, `{"Namespace":"Library/Loans","x":"&Namespace=Library/Films&y="}`, neededPermission{publish, ""}, "", 0},
		"the namespace beside a separator":                     {metric, `{"Namespace":"Library/Loans","x":"R&D = 1"}`, neededPermission{publish, ""}, "", http.StatusOK},
		"another namespace for a reader of JSON":               {strings.Replace(metric, "[[", `[["x-amz-target","PutMetricData"],[`, 1), `{"Namespace":"Library/Films","x":"&Action=PutMetricData&Namespace=Library/Loans&y="}`, neededPermission{publish, ""}, "", 0},
		"another namespace for a reader of CBOR":               {`"url":"https://monitoring.us-east-1.amazonaws.com/service/GraniteServiceVersion20100801/operation/PutMetricData","scope":"us-east-1/monitoring"`, "\xa2\x69Namespace\x6dLibrary/Films\x61x\x78\x37&Action=PutMetricData&Namespace=Library/Loans&Version=1", neededPermission{publish, ""}, "", 0},
		"the namespace in a form":                              {`"url":"https://monitoring.us-east-1.amazonaws.com/","scope":"us-east-1/monitoring"`, "Action=PutMetricData&Namespace=Library%2FLoans", neededPermission{publish, ""}, "", http.StatusOK},
		"the stacks of the Region":                             {`"url":"https://cloudformation.us-east-1.amazonaws.com/","scope":"us-east-1/cloudformation"`, "Action=ListStacks&Version=2010-05-15", neededPermission{"cloudformation:ListStacks", "arn:aws:cloudformation:us-east-1:000000000000:*"}, "", http.StatusOK},
		"a permission that nobody has":                         {reader + `"us-east-1/cognito-idp"`, `{}`, neededPermission{"cognito-idp:AdminDeleteUser", readerPool}, "", 0},
		"the refusal of another role":                          {reader + `"us-east-1/cognito-idp"`, `{}`, disable, "arn:aws:sts::000000000000:assumed-role/other/x", 0},
		"a Region without a simulator":                         {reader + `"eu-west-9/cognito-idp"`, `{}`, disable, "", 0},
		"no service":                                           {reader + `"us-east-1"`, `{}`, disable, "", 0},
		"a service that is no name":                            {reader + `"us-east-1/a/b"`, `{}`, disable, "", 0},
		"an API of a customer":                                 {reader + `"us-east-1/execute-api"`, `{}`, disable, "", 0},
		"Amazon S3":                                            {reader + `"us-east-1/s3"`, `{}`, disable, "", 0},
		"a host that is not of AWS":                            {`"url":"https://api.example.com/","scope":"us-east-1/cognito-idp"`, `{}`, disable, "", 0},
		"a request without a form of its own": {`"url":"https://lambda.us-east-1.amazonaws.com/2015-03-31/functions/loans/invocations","scope":"us-east-1/lambda",
			"headers":[["X-Amz-Invocation-Type","Event"],["X-Amz-Date","20200101T000000Z"],["X-Amz-Security-Token","of the function"],["X-Other","no"]]`, `{"loan":1}`, invoke, "", http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			s := repeatStage(t, policy, nil)
			var got http.Header
			serve := s.more
			s.more = func(w http.ResponseWriter, r *http.Request, operation string, form url.Values, body []byte) bool {
				if strings.Contains(r.Header.Get("Authorization"), standInKey) {
					got = r.Header
					if string(body) != tc.body {
						t.Errorf("the emulator got %s", body)
					}
					w.Header().Set("X-Amzn-Requestid", "second")
					fmt.Fprint(w, `{"done":true}`)
					return true
				}
				return serve(w, r, operation, form, body)
			}
			resource := ""
			if tc.need.resource != "" {
				resource = " on resource: " + tc.need.resource
			}
			who := cmp.Or(tc.who, "arn:aws:sts::000000000000:assumed-role/reports/"+strings.Split(stageSession, ":")[1])
			refusal := fmt.Sprintf(`{"__type":"AccessDeniedException","message":%q}`, "User: "+who+fmt.Sprintf(strings.Replace(refused, " because", resource+" because", 1), tc.need.action, tc.need.action))
			var request functionRequest
			message := fmt.Sprintf(`{"method":"POST",%s,"body":%q,"refusal":{"status":400,"type":"","body":%q}}`, tc.request, base64.StdEncoding.EncodeToString([]byte(tc.body)), base64.StdEncoding.EncodeToString([]byte(refusal)))
			if err := json.Unmarshal([]byte(message), &request); err != nil {
				t.Fatal(err)
			}
			e := &functionEgress{emulator: s.routes.emulator, standIns: s.routes.standIns, calls: newRoleCalls(s.routes.emulator, nil)}
			reply := e.send(t.Context(), "us-east-1", stageSession, roleCaller{}, request)
			if reply.Status != tc.status || (tc.status == 0) != (reply.Refused != "") {
				t.Fatalf("%+v %s after %v", reply, reply.Body, s.calls)
			}
			if tc.status == 0 {
				if got != nil {
					t.Error("the request ran")
				}
				return
			}
			if string(reply.Body) != `{"done":true}` || !slices.Contains(reply.Headers, [2]string{"x-amzn-requestid", "second"}) {
				t.Errorf("reply %+v", reply)
			}
			if got.Get("X-Other") != "" || got.Get("X-Amz-Security-Token") == "of the function" || got.Get("X-Amz-Date") == "20200101T000000Z" || strings.Contains(tc.request, "Invocation") && got.Get("X-Amz-Invocation-Type") != "Event" {
				t.Errorf("headers %v", got)
			}
			request.Refusal = nil // The function has not sent this request to the emulator.
			if reply := e.send(t.Context(), "us-east-1", stageSession, roleCaller{}, request); reply.Refused != "unknown_service" {
				t.Errorf("without a refusal: %+v", reply)
			}
			s.settle()
		})
	}
}

func TestFunctionHostsAreChecked(t *testing.T) {
	text := filepath.Join(t.TempDir(), "text")
	if err := os.WriteFile(text, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	many := make([]string, egressMaxHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example.com=direct", i)
	}
	functions := []string{"AWS::Lambda::Function"}
	for name, test := range map[string]struct {
		types, hosts []string
		ca, message  string
	}{
		"nothing":           {functions, nil, "", ""},
		"direct":            {functions, []string{"api.example.com=direct"}, "", ""},
		"local":             {functions, []string{"api.example.com=https://127.0.0.1:8443"}, ca, ""},
		"other types":       {[]string{"AWS::IAM::Role"}, []string{"api.example.com=direct"}, "", "requires a policy"},
		"CA only":           {functions, nil, ca, "requires --aws-lambda-host"},
		"no CA":             {functions, []string{"api.example.com=https://127.0.0.1:8443"}, "", "requires --aws-lambda-host-ca"},
		"CA is text":        {functions, []string{"api.example.com=direct"}, text, "PEM file"},
		"CA is missing":     {functions, []string{"api.example.com=direct"}, text + "x", "PEM file"},
		"too many":          {functions, many, "", "at most 32 hosts"},
		"twice":             {functions, []string{"api.example.com=direct", "api.example.com=direct"}, "", "expected distinct"},
		"wildcard":          {functions, []string{"*.example.com=direct"}, "", "expected distinct"},
		"any host":          {functions, []string{"*=direct", "api.example.com=direct"}, "", ""},
		"any host locally":  {functions, []string{"*=https://127.0.0.1:8443"}, ca, "expected distinct"},
		"address":           {functions, []string{"192.0.2.1=direct"}, "", "expected distinct"},
		"single label":      {functions, []string{"localhost=direct"}, "", "expected distinct"},
		"upper case":        {functions, []string{"API.example.com=direct"}, "", "expected distinct"},
		"port in name":      {functions, []string{"api.example.com:443=direct"}, "", "expected distinct"},
		"no target":         {functions, []string{"api.example.com"}, "", "must be direct or"},
		"another address":   {functions, []string{"api.example.com=https://192.0.2.1:443"}, ca, "must be direct or"},
		"plain HTTP":        {functions, []string{"api.example.com=http://127.0.0.1:80"}, ca, "must be direct or"},
		"path in target":    {functions, []string{"api.example.com=https://127.0.0.1:443/x"}, ca, "must be direct or"},
		"an AWS host":       {functions, []string{"sts.us-east-1.amazonaws.com=direct"}, "", "the emulators answer for AWS"},
		"an AWS host in CN": {functions, []string{"sts.cn-north-1.amazonaws.com.cn=direct"}, "", "the emulators answer for AWS"},
		"a dual-stack host": {functions, []string{"lambda.us-east-1.api.aws=direct"}, "", "the emulators answer for AWS"},
	} {
		c := newEgressCloud(t)
		routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: provisioningRoutes(t, c.fakeEmulator).emulator}
		if err := routes.ConfigureProvisioning(test.types, nil); err != nil {
			t.Fatal(err)
		}
		err := routes.SelectFunctionHosts(test.hosts, test.ca)
		if test.message == "" && err != nil || test.message != "" && (err == nil || !strings.Contains(err.Error(), test.message)) {
			t.Errorf("%s: %v", name, err)
		}
		routes.ServeOwned(http.NotFoundHandler(), "secret")
		on := routes.provisioner.egress != nil
		if on != (test.message == "" && name != "nothing") {
			t.Errorf("%s: enabled %v", name, on)
		}
		if on {
			if err := routes.provisioner.egress.open(t.Context(), "us-east-1"); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		routes.Close()
		c.locked(func() {
			if hosts := c.objects[egressTestBucket+"/hosts.json"]; on && hosts != "[]" {
				t.Errorf("%s: %q after the end", name, hosts)
			}
		})
	}
	var none *ServiceRoutes
	if none.SelectFunctionHosts(nil, "") != nil || none.SelectFunctionHosts([]string{"api.example.com=direct"}, "") == nil {
		t.Error("without routes")
	}
}

func TestAnyHostIsAPublicOne(t *testing.T) {
	hosts, err := functionHosts([]string{anyHost + "=direct", "ship.example=direct"}, "")
	if err != nil {
		t.Fatal(err)
	}
	e := &functionEgress{hosts: hosts}
	ctx, leave := context.WithCancel(t.Context())
	leave() // No request leaves this computer.
	for name, refused := range map[string]bool{
		"ship.example": false, "other.example": false,
		"pool.auth.us-east-1.amazoncognito.com": true, "d1.cloudfront.net": true, "quay.s3.amazonaws.com": true,
		"tide.invalid": true, "192.0.2.1": true, "localhost": true, "tide.localhost": true,
		"amazonaws.com": true, "tide.lambda-url.us-east-1.on.aws": true, "console.aws.amazon.com": true,
	} {
		reply := e.send(ctx, "us-east-1", "", roleCaller{}, functionRequest{Method: http.MethodGet, URL: "https://" + name + "/"})
		if (reply.Refused == "unknown_service") != refused {
			t.Errorf("%s: %+v", name, reply)
		}
	}
	for address, public := range map[string]bool{
		"8.8.4.4:443": true, "[2600::7]:443": true, "[64:ff9b::808:404]:443": true,
		"100.100.100.200:80": false, "192.0.0.192:80": false, "198.18.0.1:443": false, "240.0.0.1:443": false, "0.1.2.3:443": false,
		"[64:ff9b::a9fe:a9fe]:80": false, "[64:ff9b:1::7]:443": false, "[2002:7f00:1::]:443": false, "[2001:db8::7]:443": false, "[fec0::1]:443": false, "[::7f00:1]:443": false,
		"127.0.0.1:443": false, "10.1.2.3:443": false, "192.168.0.7:443": false, "169.254.169.254:80": false, "[::1]:443": false, "[::ffff:127.0.0.1]:443": false, "[fe80::1]:443": false, "x": false,
	} {
		if err := publicAddress("tcp", address, nil); (err == nil) != public {
			t.Errorf("%s: %v", address, err)
		}
	}
	// A server on the internet has public addresses of its own.
	defer func(before func() ([]net.Addr, error)) { ownAddresses = before }(ownAddresses)
	ownAddresses = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IPv4(8, 8, 4, 4), Mask: net.CIDRMask(24, 32)}}, nil
	}
	for address, public := range map[string]bool{"8.8.4.4:443": false, "[::ffff:8.8.4.4]:443": false, "8.8.4.5:443": true} {
		if err := publicAddress("tcp", address, nil); (err == nil) != public {
			t.Errorf("%s from 8.8.4.4: %v", address, err)
		}
	}
}

func TestOnlyConfiguredEgressChangesFunctions(t *testing.T) {
	const template = `{"Resources":{"Fn":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"nodejs24.x"}},"Py":{"Type":"AWS::Lambda::Function","Properties":{"Runtime":"python3.13"}}}}`
	for name, test := range map[string]struct {
		hosts  []string
		builds bool
		layers string
	}{
		"off":            {nil, false, "tenka-node-compat tenka-python-compat"},
		"a host":         {[]string{"api.example.com=direct"}, false, "tenka-node-egress tenka-python-compat"},
		"Tenka's builds": {nil, true, "tenka-node-egress tenka-python-compat"},
	} {
		c := newEgressCloud(t)
		routes := provisioningRoutes(t, c.fakeEmulator)
		if err := routes.SelectFunctionHosts(test.hosts, ""); err != nil {
			t.Fatal(err)
		}
		if test.builds {
			routes.external["codebuild"] = false
		}
		routes.ServeOwned(http.NotFoundHandler(), "secret")
		if w := operatorCall(t, routes, createStack(template)); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		resources := c.sent()
		if options := object(object(object(object(resources["Fn"])["Properties"])["Environment"])["Variables"])["NODE_OPTIONS"]; options != "--require=/opt/nodejs/tenka-compat.cjs" {
			t.Errorf("%s: NODE_OPTIONS %v", name, options)
		}
		c.locked(func() {
			var published []string
			for _, layer := range c.layers {
				published = append(published, strings.Split(layer["LayerVersionArn"], ":")[6])
			}
			if got := strings.Join(published, " "); got != test.layers {
				t.Errorf("%s: published %s", name, got)
			}
			if on := len(c.buckets) + len(c.queues); (on != 0) != (test.hosts != nil || test.builds) {
				t.Errorf("%s: %d buckets and queues", name, on)
			}
		})
	}
	c := newEgressCloud(t)
	routes := provisioningRoutes(t, c.fakeEmulator)
	if err := routes.SelectFunctionHosts([]string{"api.example.com=direct"}, ""); err != nil {
		t.Fatal(err)
	}
	routes.ServeOwned(http.NotFoundHandler(), "secret")
	c.locked(func() { c.status["CreateQueue"] = http.StatusForbidden })
	if w := operatorCall(t, routes, createStack(template)); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "cannot prepare the queue for the requests of Lambda functions") {
		t.Errorf("without a queue: %d %s", w.Code, w.Body)
	}
	if archive, err := provision.CompatLayer(provision.EgressLayer); err != nil || len(archive) == 0 {
		t.Errorf("no layer: %v", err)
	}
}
