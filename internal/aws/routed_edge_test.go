package aws

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const edgeTemplate = `Parameters:
  Network:
    Type: String
Resources:
  Archive:
    Type: AWS::Logs::LogGroup
    Properties:
      LogGroupName: aws-waf-logs-training
  Filter:
    Type: AWS::WAFv2::WebACL
    Properties:
      Name: !Sub "perimeter-${Network}"
      Scope: CLOUDFRONT
      DefaultAction: {Block: {}}
      VisibilityConfig:
        MetricName: ingress
        SampledRequestsEnabled: false
        CloudWatchMetricsEnabled: true
      Rules:
        - Name: burst
          Priority: 1
          Action: {Block: {}}
          Statement:
            RateBasedStatement: {Limit: 800, AggregateKeyType: IP}
          VisibilityConfig: {MetricName: burst, CloudWatchMetricsEnabled: true, SampledRequestsEnabled: true}
  Record:
    Type: AWS::WAFv2::LoggingConfiguration
    Properties:
      ResourceArn: !GetAtt Filter.Arn
      LogDestinationConfigs:
        - !Sub 'arn:${AWS::Partition}:logs:${AWS::Region}:${AWS::AccountId}:log-group:${Archive}'
Outputs:
  Policy:
    Value: !GetAtt Filter.Arn
`

func TestRoutedEdgeLifecycle(t *testing.T) {
	for _, name := range []string{
		"commit", "wrong-resource", "cancel", "retry-delete", "gone", "rolled-back", "masked-parameter", "missing-parameter",
		// The first answer says nothing about this stack, although some of these
		// are complete. The stack stays until there is a better one.
		"unread-resources", "refused-resources", "no-resources", "resources-of-another", "half-the-resources", "wrong-stack", "no-stack", "half-a-stack",
	} {
		t.Run(name, func(t *testing.T) {
			const stack = "arn:aws:cloudformation:us-east-1:123456789012:stack/ArchiveStack/abc"
			const change = "arn:aws:cloudformation:us-east-1:123456789012:changeSet/Provision/abc"
			const region = "us-east-1"
			const resource = "<LogicalResourceId>Archive</LogicalResourceId><ResourceType>AWS::Logs::LogGroup</ResourceType>"
			const physical = resource + "<PhysicalResourceId>aws-waf-logs-training</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus>"
			const identity = "<StackId>" + stack + "</StackId><ChangeSetId>" + change + "</ChangeSetId>"
			const desc = "<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>" + stack + "</StackId><StackStatus>CREATE_COMPLETE</StackStatus><Parameters><member><ParameterKey>Network</ParameterKey><ParameterValue>train</ParameterValue></member></Parameters></member></Stacks></DescribeStacksResult></DescribeStacksResponse>"
			removed := make(chan bool, 1)
			retry, unread := make(chan bool, 1), make(chan bool, 1)
			first := func(names ...string) bool {
				if !slices.Contains(names, name) || len(unread) != 0 {
					return false
				}
				unread <- true
				return true
			}
			backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil || !strings.Contains(r.Header.Get("Authorization"), "/cloudformation/") {
					t.Error("invalid delegated request")
					w.WriteHeader(403)
					return
				}
				action := r.Form.Get("Action")
				if action != "CreateChangeSet" {
					if action == "DescribeChangeSet" {
						if r.Form.Has("StackName") || r.Form.Get("IncludePropertyValues") != "true" {
							t.Error("changed optional CLI fields")
						}
					} else if r.Form.Get("StackName") != stack {
						t.Error("expected immutable backend stack identifier")
					}
					if strings.HasSuffix(action, "ChangeSet") && r.Form.Get("ChangeSetName") != change {
						t.Error("expected immutable backend change set identifier")
					}
				}
				switch action {
				case "CreateChangeSet":
					body := r.Form.Get("TemplateBody")
					if strings.Contains(body, "WAFv2") || !strings.Contains(body, "Logs::LogGroup") {
						t.Error("unrelated resources changed")
					}
					io.WriteString(w, "<CreateChangeSetResponse><CreateChangeSetResult><StackId>"+stack+"</StackId><Id>"+change+"</Id></CreateChangeSetResult></CreateChangeSetResponse>")
				case "DescribeChangeSet":
					io.WriteString(w, "<DescribeChangeSetResponse xmlns=\"http://cloudformation.amazonaws.com/doc/2010-05-15/\"><DescribeChangeSetResult>"+identity+"<Changes><member><Type>Resource</Type><ResourceChange><Action>Add</Action>"+resource+"</ResourceChange></member></Changes></DescribeChangeSetResult><ResponseMetadata><RequestId>request</RequestId></ResponseMetadata></DescribeChangeSetResponse>")
				case "DeleteChangeSet":
					report(t, "a removal", removed, true)
					io.WriteString(w, "<DeleteChangeSetResponse><ResponseMetadata><RequestId>request</RequestId></ResponseMetadata></DeleteChangeSetResponse>")
				case "ExecuteChangeSet":
					io.WriteString(w, "<ExecuteChangeSetResponse/>")
				case "DescribeStacks":
					if len(removed) != 0 {
						io.WriteString(w, strings.Replace(desc, "CREATE_COMPLETE", "DELETE_COMPLETE", 1))
						return
					}
					response := desc
					if first("wrong-stack", "no-stack", "half-a-stack") {
						response = map[string]string{"wrong-stack": strings.NewReplacer(stack, stack+"-other", "CREATE_COMPLETE", "ROLLBACK_COMPLETE").Replace(desc), "half-a-stack": strings.TrimSuffix(desc, "</DescribeStacksResponse>"),
							"no-stack": "<DescribeStacksResponse><DescribeStacksResult><Stacks/></DescribeStacksResult></DescribeStacksResponse>"}[name]
					}
					switch name {
					case "gone":
						w.WriteHeader(http.StatusBadRequest)
						response = "<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack with id " + stack + " does not exist</Message></Error></ErrorResponse>"
					case "rolled-back":
						response = strings.Replace(desc, "CREATE_COMPLETE", "ROLLBACK_COMPLETE", 1)
					case "masked-parameter":
						response = strings.Replace(desc, ">train<", ">****<", 1)
					case "missing-parameter":
						response = strings.Replace(desc, ">Network<", ">Other<", 1)
					}
					io.WriteString(w, response)
				case "DescribeStackResources":
					row, end := "<member><StackId>"+stack+"</StackId>"+physical+"</member>", "</DescribeStackResourcesResponse>"
					switch {
					case first("unread-resources"):
						w.WriteHeader(http.StatusServiceUnavailable)
					case first("refused-resources"):
						w.WriteHeader(http.StatusForbidden)
						row = strings.Replace(row, "Logs::LogGroup", "S3::Bucket", 1)
					case first("no-resources"):
						row = ""
					case first("resources-of-another"):
						row += strings.Replace(row, stack, stack+"-different", 1)
					case first("half-the-resources"):
						end = ""
					case name == "wrong-resource":
						row = strings.Replace(row, "Logs::LogGroup", "S3::Bucket", 1)
					}
					io.WriteString(w, "<DescribeStackResourcesResponse><DescribeStackResourcesResult><StackResources>"+row+"</StackResources></DescribeStackResourcesResult>"+end)
				case "ListStackResources":
					io.WriteString(w, "<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member>"+physical+"</member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>")
				case "DescribeStackEvents":
					io.WriteString(w, "<DescribeStackEventsResponse><DescribeStackEventsResult><StackEvents><member><StackId>"+stack+"</StackId><EventId>archive-created</EventId>"+physical+"</member></StackEvents></DescribeStackEventsResult></DescribeStackEventsResponse>")
				case "DeleteStack":
					if name == "retry-delete" && len(retry) == 0 {
						retry <- true
						io.WriteString(w, "<ErrorResponse/>")
						return
					}
					report(t, "a removal", removed, true)
					io.WriteString(w, "<DeleteStackResponse/>")
				default:
					t.Error("unexpected action")
					w.WriteHeader(400)
				}
			}))
			defer backend.Close()
			emulator := &localEmulator{host: strings.TrimPrefix(backend.URL, "https://"), key: "synth", secret: "test signing key", transport: backend.Client().Transport.(*http.Transport)}
			s := &routedStacks{edge: true, plans: map[string]*routedPlan{}}
			call := func(op string, status int) string {
				t.Helper()
				f := cfnFields(op, "ArchiveStack")
				if strings.Contains(op, "ChangeSet") {
					f.Set("ChangeSetName", "Provision")
				}
				if op == "DescribeChangeSet" {
					f.Del("StackName")
					f.Set("ChangeSetName", change)
					f.Set("IncludePropertyValues", "true")
				}
				if op == "CreateChangeSet" {
					f.Set("ChangeSetType", "CREATE")
					f.Set("TemplateBody", edgeTemplate)
				}
				w := httptest.NewRecorder()
				if !s.serve(context.Background(), w, emulator, region, []byte(f.Encode())) || w.Code != status {
					t.Fatalf("%s %d: %s", op, w.Code, w.Body.String())
				}
				return w.Body.String()
			}
			call("CreateChangeSet", 200)
			if raw := call("DescribeChangeSet", 200); !strings.Contains(raw, resource) || !strings.Contains(raw, routedLoggingType) || !strings.Contains(raw, stackWebACL) {
				t.Fatal("missing additions")
			}
			if !strings.Contains(call("GetTemplate", 200), "!GetAtt Filter.Arn") {
				t.Fatal("original template missing")
			}
			switch name {
			case "cancel":
				call("DeleteChangeSet", 200)
			case "wrong-resource", "gone", "rolled-back", "masked-parameter", "missing-parameter":
				if !strings.Contains(call("ExecuteChangeSet", 400), "Stack rollback requested") {
					t.Fatal("expected rollback of the original stack")
				}
			default:
				call("ExecuteChangeSet", 200)
				call("ExecuteChangeSet", 400)
				call("UpdateStack", 501)
				var out struct {
					Arn string `xml:"DescribeStacksResult>Stacks>member>Outputs>member>OutputValue"`
				}
				if xml.Unmarshal([]byte(call("DescribeStacks", 200)), &out) != nil || !strings.Contains(out.Arn, ":global/webacl/perimeter-train/") {
					t.Fatal("missing output")
				}
				for _, op := range []string{"DescribeStackResources", "ListStackResources", "DescribeStackEvents"} {
					if raw := call(op, 200); !strings.Contains(raw, out.Arn) || !strings.Contains(raw, physical) || strings.Count(raw, "<member>") != 3 {
						t.Fatalf("wrong %s membership", op)
					}
				}
				var list struct {
					ACLs []WAFSummary `json:"WebACLs"`
				}
				read := func(op string, params map[string]string, status int) []byte {
					t.Helper()
					w := httptest.NewRecorder()
					data, _ := json.Marshal(params)
					if !s.serveEdge(t.Context(), w, region, op, data) || w.Code != status {
						t.Fatalf("%s returned %d", op, w.Code)
					}
					return w.Body.Bytes()
				}
				if json.Unmarshal(read("ListWebACLs", map[string]string{"Scope": "CLOUDFRONT"}, 200), &list) != nil || len(list.ACLs) != 1 {
					t.Fatal("missing global policy")
				}
				acl := list.ACLs[0]
				fields := map[string]string{"Scope": "CLOUDFRONT", "Id": acl.ID, "Name": acl.Name}
				if !strings.Contains(string(read("GetWebACL", fields, 200)), `"Limit":800`) {
					t.Fatal("numeric policy lost")
				}
				read("DeleteWebACL", fields, 501)
				read("GetLoggingConfiguration", map[string]string{"ResourceArn": out.Arn}, 200)
				if name == "retry-delete" {
					call("DeleteStack", 500)
					if len(s.plans) != 1 {
						t.Fatal("lost pending cleanup")
					}
					read("GetWebACL", fields, 400)
					call("DescribeStacks", 400)
				}
				call("DeleteStack", 200)
				read("GetWebACL", fields, 400)
				read("GetLoggingConfiguration", map[string]string{"ResourceArn": out.Arn}, 400)
			}
			if len(s.plans) != 0 || len(removed) != 1 {
				t.Fatal("stack cleanup failed")
			}
		})
	}
}

func TestRoutedStackOwnership(t *testing.T) {
	for _, flags := range [][]string{{"cloudformation.resources=tenka"}, {"wafv2.cloudfront=tenka"}, {"wafv2.cloudfront=aws-emulator"}, {"cloudformation.resources=tenka", "cloudformation.resources=tenka"}} {
		if _, err := NewServiceRoutes(flags, ""); err == nil {
			t.Errorf("accepted %v", flags)
		}
	}
	s := &routedStacks{plans: map[string]*routedPlan{"one": {region: "us-east-1", name: "Alpha", id: "one", change: "New", changeID: "first"}}}
	if _, err := s.lookup("us-east-1", "Beta", "first"); err == nil {
		t.Fatal("adopted another stack")
	}
	if got, err := s.lookup("us-east-2", "Alpha", "first"); got != nil || err != nil {
		t.Fatal("cross region lookup")
	}
	const first, second = "arn:aws:cloudformation:us-east-1:123456789012:changeSet/New/first", "arn:aws:cloudformation:us-east-1:123456789012:changeSet/New/second"
	s.plans["one"].changeID = first
	s.plans["unproven"] = &routedPlan{region: "us-east-1", name: "Beta", change: "New"}
	for request, want := range map[[2]string]*routedPlan{
		{"", first}: s.plans["one"], {"one", first}: s.plans["one"], {"Alpha", "New"}: s.plans["one"], {"one", ""}: s.plans["one"],
		{"", second}: s.plans["unproven"], {"Beta", "New"}: s.plans["unproven"], {"Beta", ""}: s.plans["unproven"], {"Gamma", "New"}: nil,
	} {
		if got, err := s.lookup("us-east-1", request[0], request[1]); got != want || err != nil {
			t.Errorf("%v: %+v, %v", request, got, err)
		}
	}
	delete(s.plans, "unproven")
	w := httptest.NewRecorder()
	bad := url.Values{"Action": {"DeleteStack", "DescribeStacks"}, "StackName": {"Alpha"}, "Version": {"2010-05-15"}}
	if !s.serve(t.Context(), w, nil, "us-east-1", []byte(bad.Encode())) || w.Code != 400 {
		t.Fatal("accepted ambiguous action")
	}
	for _, field := range []string{"NextToken", "LogicalResourceId", "PhysicalResourceId"} {
		f := cfnFields("DescribeStackResources", "Alpha")
		f.Set(field, "item")
		w := httptest.NewRecorder()
		if !s.serve(t.Context(), w, nil, "us-east-1", []byte(f.Encode())) || w.Code != 400 {
			t.Fatalf("accepted unsupported %s", field)
		}
	}
	s.plans["one"].physical = map[string]string{"Bucket": "tracked"}
	for _, created := range []string{"", "2026-01-01T00:00:00Z"} {
		s.plans["one"].created = created
		for _, id := range []string{"tracked", "other"} {
			f := cfnFields("DescribeStackResources", "")
			f.Del("StackName")
			f.Set("PhysicalResourceId", id)
			w := httptest.NewRecorder()
			handled := s.serve(t.Context(), w, nil, "us-east-1", []byte(f.Encode()))
			if handled != (id == "tracked" || created == "") || handled && w.Code != 400 {
				t.Errorf("incorrect physical ID routing for %q, created %q", id, created)
			}
		}
	}
}

func TestRoutedEdgeDispatch(t *testing.T) {
	s := &routedStacks{edge: true, plans: map[string]*routedPlan{}}
	for _, action := range []string{"CreateStack", "UpdateStack"} {
		for _, template := range []string{edgeTemplate, "Resources: {Bucket: {Type: AWS::S3::Bucket}}"} {
			f := cfnFields(action, "Separate")
			f.Set("TemplateBody", template)
			w := httptest.NewRecorder()
			handled := s.serve(t.Context(), w, nil, "us-east-1", []byte(f.Encode()))
			if handled != (template == edgeTemplate) || handled && w.Code != 400 {
				t.Fatalf("incorrect %s routing", action)
			}
		}
	}
	for _, scope := range []string{"regional", "global"} {
		arn := "arn:aws:wafv2:us-east-1:123456789012:" + scope + "/webacl/test/one"
		w := httptest.NewRecorder()
		handled := s.serveEdge(t.Context(), w, "us-east-1", "ListResourcesForWebACL", []byte(`{"WebACLArn":"`+arn+`"}`))
		if handled != (scope == "global") || handled && w.Code != 501 {
			t.Fatalf("incorrect %s WAF routing", scope)
		}
	}
}

func TestRoutedStackReadOwnership(t *testing.T) {
	p := &routedPlan{id: "here", changeID: "change", created: "ready", outputs: map[string]string{"Policy": "bound"}}
	const stack = "<member><StackId>here</StackId><StackStatus>CREATE_COMPLETE</StackStatus></member>"
	const foreign = "<member><StackId>there</StackId><StackStatus>CREATE_COMPLETE</StackStatus></member>"
	for _, tc := range []struct {
		action, body string
		valid        bool
	}{
		{"DescribeStacks", "<Stacks>" + stack + "</Stacks>", true},
		{"DescribeStacks", "<Stacks>" + strings.Replace(stack, "</member>", "<Outputs><member><OutputKey>Policy</OutputKey></member></Outputs></member>", 1) + "</Stacks>", false},
		{"DescribeChangeSet", "<ChangeSetId>change</ChangeSetId><Changes><member><ResourceChange><LogicalResourceId>Unknown</LogicalResourceId></ResourceChange></member></Changes>", false},
		{"DescribeStacks", "<Stacks>" + foreign + stack + "</Stacks>", false},
		{"DescribeStacks", "<Stacks>" + foreign + "</Stacks>", false},
		{"DescribeChangeSet", "<ChangeSetId>change</ChangeSetId><Changes/>", true},
		{"DescribeChangeSet", "<StackId>here</StackId><Changes/>", true},
		{"DescribeChangeSet", "<ChangeSetId>change</ChangeSetId><StackId>there</StackId><Changes/>", false},
		{"DescribeChangeSet", "<ChangeSetId>other</ChangeSetId><StackId>here</StackId><Changes/>", false},
		{"DescribeChangeSet", "<ChangeSetId>change</ChangeSetId><StackName>other</StackName><Changes/>", false},
		{"DescribeChangeSet", "<Changes/>", false},
		{"DescribeChangeSet", "<ChangeSetId>change</ChangeSetId><NextToken>more</NextToken><Changes/>", false},
		{"DescribeStackEvents", "<StackEvents>" + foreign + "</StackEvents>", false},
	} {
		a := tc.action
		data := []byte("<" + a + "Response><" + a + "Result>" + tc.body + "</" + a + "Result></" + a + "Response>")
		result, err := routedResponse(a, data)
		if err == nil {
			_, err = p.include(a, data, result)
		}
		if (err == nil) != tc.valid {
			t.Errorf("unexpected %s acceptance for %s", a, tc.body)
		}
	}
	if _, err := routedResponse("DeleteStack", []byte("<DeleteStackResponse/><ErrorResponse/>")); err == nil {
		t.Fatal("ambiguous delete response accepted")
	}
}

func TestRoutedStackBindingMembership(t *testing.T) {
	p := &routedPlan{id: "arn:aws:cloudformation:us-east-1:123456789012:stack/Test/one", region: "us-east-1"}
	var err error
	p.delegates, err = routedDelegates("Resources: {Bucket: {Type: AWS::S3::Bucket}, Archive: {Type: AWS::Logs::LogGroup}, Optional: {Type: AWS::S3::Bucket, Condition: Enabled}}")
	if err != nil {
		t.Fatal(err)
	}
	row := routedResource{StackID: p.id, ID: "Bucket", Physical: "example", Kind: "AWS::S3::Bucket", Status: "CREATE_COMPLETE"}
	archive := routedResource{StackID: p.id, ID: "Archive", Physical: "archive", Kind: "AWS::Logs::LogGroup", Status: "CREATE_COMPLETE"}
	if _, _, err := p.bindings([]routedResource{row, archive}, false); err != nil {
		t.Fatal(err)
	}
	bad := archive
	bad.Kind = "AWS::S3::Bucket"
	for _, rows := range [][]routedResource{nil, {row}, {row, bad}, {row, archive, archive}} {
		if _, _, err := p.bindings(rows, false); err == nil {
			t.Fatal("accepted inconsistent bindings")
		}
	}
	p.physical = map[string]string{"Bucket": "another", "Archive": "archive"}
	if _, _, err := p.bindings([]routedResource{row, archive}, true); err == nil {
		t.Fatal("accepted reassigned physical resource")
	}
}

func TestRoutedStackRefusesAmbiguousLifecycleRequests(t *testing.T) {
	p := &routedPlan{region: "us-east-1", name: "Alpha", id: "one", change: "New", changeID: "first"}
	s := &routedStacks{plans: map[string]*routedPlan{p.id: p}}
	for _, tc := range []struct{ action, field, value string }{
		{"DeleteStack", "Version", "unsupported"},
		{"DeleteStack", "DeletionMode", "FORCE_DELETE_STACK"},
		{"DeleteStack", "RetainResources.member.1", "Archive"},
		{"DescribeStacks", "ChangeSetName", p.changeID},
		{"GetTemplate", "TemplateStage", "Processed"},
		{"DescribeChangeSet", "ChangeSetName", "unrelated"},
	} {
		fields := cfnFields(tc.action, p.name)
		fields.Set(tc.field, tc.value)
		w := httptest.NewRecorder()
		if !s.serve(t.Context(), w, nil, p.region, []byte(fields.Encode())) || w.Code != 400 || p.failed || s.plans[p.id] != p {
			t.Errorf("%s with %s must be rejected without retiring the plan", tc.action, tc.field)
		}
	}
}

func TestRoutedWebACLBindings(t *testing.T) {
	p := &routedPlan{region: "us-east-1", id: "arn:aws:cloudformation:us-east-1:123456789012:stack/Filter/one"}
	var err error
	p.delegates, err = routedDelegates("Resources: {Edge: {Type: AWS::WAFv2::WebACL}}")
	if err != nil {
		t.Fatal(err)
	}
	for scope, owner := range map[string]string{"CLOUDFRONT": "global", "REGIONAL": "regional", "OTHER": ""} {
		row := routedResource{StackID: p.id, ID: "Edge", Kind: stackWebACL, Physical: "Filter|key|" + scope, Status: "CREATE_COMPLETE"}
		refs, attrs, err := p.bindings([]routedResource{row}, false)
		if owner == "" {
			if err == nil {
				t.Fatal("accepted unsupported WebACL scope")
			}
			continue
		}
		want := "arn:aws:wafv2:us-east-1:123456789012:" + owner + "/webacl/Filter/key"
		if err != nil || refs["Edge"] != row.Physical || attrs["Edge.Arn"] != want {
			t.Errorf("wrong reference or ARN for %s", scope)
		}
	}
}

func TestRoutedEdgeRefusesUnsupportedReads(t *testing.T) {
	s := &routedStacks{edge: true}
	for _, tc := range []struct{ region, operation, body string }{
		{"us-east-1", "ListWebACLs", "null"},
		{"us-west-2", "ListWebACLs", `{"Scope":"CLOUDFRONT"}`},
		{"us-east-1", "ListWebACLs", `{"Scope":"CLOUDFRONT","Limit":1}`},
		{"us-east-1", "GetWebACL", `{"Scope":"CLOUDFRONT","Name":"Example"}`},
		{"us-east-1", "GetLoggingConfiguration", `{"Scope":"CLOUDFRONT"}`},
	} {
		w := httptest.NewRecorder()
		if !s.serveEdge(t.Context(), w, tc.region, tc.operation, []byte(tc.body)) || w.Code != 400 {
			t.Errorf("%s in %s was not refused by the edge owner", tc.operation, tc.region)
		}
	}
}

func TestRoutedStackSnapshot(t *testing.T) {
	const region = "us-east-1"
	const root = "arn:aws:cloudformation:us-east-1:123456789012:stack/"
	const prefix = "<DescribeStacksResponse><DescribeStacksResult><Stacks>"
	const suffix = "</Stacks></DescribeStacksResult><ResponseMetadata><RequestId>kept</RequestId></ResponseMetadata></DescribeStacksResponse>"
	member := func(name string) string {
		return "<member><StackName>" + name + "</StackName><StackId>" + root + name + "/abc</StackId><StackStatus>CREATE_COMPLETE</StackStatus><Outputs><member><OutputKey>Existing</OutputKey></member></Outputs></member>"
	}
	plain, first, second := member("Plain"), member("First"), member("Second")
	original := prefix + plain + first + second + suffix
	var status atomic.Int32
	status.Store(http.StatusOK)
	var response atomic.Value
	response.Store(original)
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("Action") != "DescribeStacks" || len(r.Form) != 2 || !strings.Contains(r.Header.Get("Authorization"), "/cloudformation/") {
			t.Error("expected unfiltered signed DescribeStacks")
			w.WriteHeader(403)
			return
		}
		w.WriteHeader(int(status.Load()))
		io.WriteString(w, response.Load().(string))
	}))
	defer backend.Close()
	e := &localEmulator{host: strings.TrimPrefix(backend.URL, "https://"), key: "synth", secret: "test signing key", transport: backend.Client().Transport.(*http.Transport)}
	a := &routedPlan{region: region, name: "First", id: root + "First/abc", created: "ready", outputs: map[string]string{"Extra": "local & scoped"}}
	b := &routedPlan{region: region, name: "Second", id: root + "Second/abc", created: "ready"}
	rs := &routedStacks{plans: map[string]*routedPlan{a.id: a, b.id: b, "other": {region: "us-west-2", failed: true}}}
	call := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		if !rs.serve(t.Context(), w, e, region, []byte("Action=DescribeStacks&Version=2010-05-15"+query)) {
			t.Fatal("bypassed composite ownership")
		}
		return w
	}
	want := prefix + plain + strings.Replace(first, "</Outputs>", "<member><OutputKey>Extra</OutputKey><OutputValue>local &amp; scoped</OutputValue></member></Outputs>", 1) + second + suffix
	if w := call(""); w.Code != 200 || w.Body.String() != want {
		t.Fatalf("aggregate response %d %s", w.Code, w.Body.String())
	}
	reject := func(query string) {
		t.Helper()
		if w := call(query); w.Code < 400 || strings.Contains(w.Body.String(), "OutputValue") || strings.Contains(w.Body.String(), "<StackId>") {
			t.Errorf("published inconsistent snapshot %d", w.Code)
		}
	}
	reject("&NextToken=next")
	for _, bad := range []string{
		plain + second, first + first + second, first + second + strings.Replace(first, "/abc", "/new", 1),
		strings.Replace(first, "<StackName>First", "<StackName>Changed", 1) + second,
		strings.Replace(first, "CREATE_COMPLETE", "CREATE_IN_PROGRESS", 1) + second,
		strings.Replace(first, "Existing", "Extra", 1) + second,
	} {
		response.Store(prefix + bad + suffix)
		reject("")
	}
	response.Store(prefix + plain + first + suffix)
	status.Store(http.StatusPartialContent)
	reject("")
	status.Store(http.StatusOK)
	response.Store(original)
	a.failed = true
	reject("")
	a.failed = false
	a.created = ""
	reject("")
}
