package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The recorded CloudTrail events reach the data lake's bucket, and the role
// that Security Lake makes for a subscriber reads its own sources and no other.
func TestSecurityLakeSubscriberReadsOnlyItsSources(t *testing.T) {
	state, objects := s3TestState(t)
	db := state.Database()
	roles, err := NewIAMRoleStore(db)
	if err != nil {
		t.Fatal(err)
	}
	queues, err := NewSQSStore(db)
	if err != nil {
		t.Fatal(err)
	}
	identities := core.NewIdentities(state)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var during func(action string)
	authorize := func(ctx context.Context, principal, action, resource string) (string, error) {
		if during != nil {
			during(action)
		}
		return identities.DecisionContext(ctx, principal, action, resource)
	}
	cfg := catalog.Config{DefaultPrincipal: core.Administrator, Account: "000000000000", Regions: Regions, Authorize: authorize,
		AuthorizeSnapshot: identities.DecisionSnapshot, EventQueueSend: LocalEventQueueSend, SecurityLake: LocalSecurityLake, CloudTrailEventHistory: true,
		Now: func() time.Time { return now }}
	engine, err := catalog.New(db, cfg, slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "securitylake" && s.Model != "cloudtrail" }))
	if err != nil {
		t.Fatal(err)
	}
	call := func(principal, method, path, body string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261201/us-east-1/securitylake/aws4_request, SignedHeaders=host, Signature=0")
		req.Header.Set("X-Simulator-Principal", principal)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return out
	}
	const admin = core.Administrator
	lake := call(admin, "POST", "/v1/datalake", `{"configurations":[{"region":"us-east-1"}],"metaStoreManagerRoleArn":"arn:aws:iam::000000000000:role/meta"}`, 200)
	bucket := lake["dataLakes"].([]any)[0].(map[string]any)["s3BucketArn"].(string)
	call(admin, "POST", "/v1/datalake/logsources/aws", `{"sources":[{"sourceName":"CLOUD_TRAIL_MGMT","regions":["us-east-1"]}]}`, 200)
	// An event that the operator supplied for an earlier day is no record of a call.
	if _, err := engine.SupplyCloudTrailEvents(t.Context(), catalog.CloudTrailSyntheticEvents{Synthetic: true, Region: "us-east-1", Events: []catalog.CloudTrailSyntheticEvent{{
		EventTime: now.Add(-24 * time.Hour), EventSource: "s3.amazonaws.com", EventName: "PutBucketPublicAccessBlock", PrincipalARN: "arn:aws:iam::000000000000:user/operations", SourceIPAddress: "203.0.113.77"}}}); err != nil {
		t.Fatal(err)
	}
	call(admin, "POST", "/v1/datalake/logsources/custom", `{"sourceName":"app","configuration":{"crawlerConfiguration":{"roleArn":"arn:aws:iam::000000000000:role/crawler"},"providerIdentity":{"principal":"111122223333","externalId":"provider"}}}`, 200)
	const subscriber = `{"subscriberName":"siem","accessTypes":["S3"],"sources":[{"awsLogSource":{"sourceName":"CLOUD_TRAIL_MGMT"}}],"subscriberIdentity":{"principal":"444455556666","externalId":"siem-ext"}}`

	// Making a subscriber makes a role, so securitylake:* alone is not enough.
	policy, _ := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"securitylake:*","Resource":"*"}]}`))
	if err := identities.Set("maker", policy); err != nil {
		t.Fatal(err)
	}
	call("maker", "POST", "/v1/subscribers", subscriber, 403)

	made := call(admin, "POST", "/v1/subscribers", subscriber, 200)["subscriber"].(map[string]any)
	path, roleName := "/v1/subscribers/"+made["subscriberId"].(string), strings.TrimPrefix(made["roleArn"].(string), "arn:aws:iam::000000000000:role/")
	call(admin, "POST", path+"/notification", `{"configuration":{"httpsNotificationConfiguration":{"endpoint":"https://siem.example","targetRoleArn":"arn:aws:iam::000000000000:role/x"}}}`, 400)
	call(admin, "POST", path+"/notification", `{"configuration":{"sqsNotificationConfiguration":{}}}`, 200)
	engine.DeliverSecurityLake(t.Context())

	messages, err := queues.Receive("us-east-1", SQSQueue{Name: roleName + "-Main-Queue"}, 10, 30)
	var notice struct {
		Detail struct{ Object struct{ Key string } }
	}
	if err != nil || len(messages) != 1 || json.Unmarshal([]byte(messages[0].Body), &notice) != nil {
		t.Fatalf("notifications %v %v", messages, err)
	}
	key := notice.Detail.Object.Key
	stored, err := objects.Get(strings.TrimPrefix(bucket, "arn:aws:s3:::"), key, "")
	if err != nil || !strings.HasPrefix(key, "aws/CLOUD_TRAIL_MGMT/2.0/region=us-east-1/accountId=000000000000/eventDay=20261201/") {
		t.Fatalf("object %q: %v", key, err)
	}
	refusedCreate := false
	for _, line := range bytes.Split(bytes.TrimSpace(stored.Data), []byte("\n")) {
		var event struct {
			Class  int `json:"class_uid"`
			Type   int `json:"type_uid"`
			Status string
			API    struct{ Operation string }
			Actor  struct{ User struct{ Name string } }
		}
		if err := json.Unmarshal(line, &event); err != nil || event.Class != 6003 {
			t.Fatalf("record %s: %v", line, err)
		}
		refusedCreate = refusedCreate || event.API.Operation == "CreateSubscriber" && event.Type == 600301 && event.Status == "Failure" && event.Actor.User.Name == "maker"
	}
	if !refusedCreate {
		t.Fatalf("the refused call is not among the records: %s", stored.Data)
	}

	access := func(action, resource, want string) {
		t.Helper()
		if got, err := identities.Decision(roleName, action, resource); err != nil || got != want {
			t.Fatalf("%s on %s is %s, want %s (%v)", action, resource, got, want, err)
		}
	}
	access("s3:GetObject", bucket+"/"+key, "allowed")
	access("s3:GetObject", bucket+"/ext/app/record", "implicitDeny")
	access("s3:ListBucket", bucket, "implicitDeny")
	role, err := roles.Get(t.Context(), roleName)
	if err != nil {
		t.Fatal(err)
	}
	caller := SDKIdentity{ARN: "arn:aws:iam::444455556666:root", Account: "444455556666"}
	for external, want := range map[string]bool{"siem-ext": true, "": false, "other": false} {
		if got, err := stsTrustAllows(role.AssumeRolePolicyDocument, caller, external); err != nil || got != want {
			t.Fatalf("external ID %q: %v %v", external, got, err)
		}
	}

	call(admin, "PUT", path, `{"sources":[{"customLogSource":{"sourceName":"app"}}]}`, 200)
	access("s3:GetObject", bucket+"/"+key, "implicitDeny")
	access("s3:GetObject", bucket+"/ext/app/record", "allowed")

	// Only a caller with iam:CreateRole brings back a role deleted in IAM.
	if err := errors.Join(roles.DeletePolicy(t.Context(), roleName, slRolePolicy), roles.Delete(t.Context(), roleName)); err != nil {
		t.Fatal(err)
	}
	policy, _ = core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["securitylake:*","iam:PutRolePolicy","sqs:*"],"Resource":"*"}]}`))
	if err := identities.Set("maker", policy); err != nil {
		t.Fatal(err)
	}
	call("maker", "PUT", path, `{"subscriberName":"renamed"}`, 403)
	call("maker", "DELETE", path+"/notification", "", 200)
	call("maker", "POST", path+"/notification", `{"configuration":{"sqsNotificationConfiguration":{}}}`, 400)
	if _, err := roles.Get(t.Context(), roleName); !slMissing(err) {
		t.Fatalf("a caller without iam:CreateRole made the role: %v", err)
	}
	call(admin, "PUT", path, `{"subscriberName":"renamed"}`, 200)
	access("s3:GetObject", bucket+"/ext/app/record", "allowed")
	call(admin, "DELETE", path, "", 200)
	if _, err := roles.Get(t.Context(), roleName); !slMissing(err) {
		t.Fatalf("the role of a deleted subscriber is still there: %v", err)
	}

	// Another role under the name is not the subscriber's: no operation changes
	// or deletes it, and it gets no access.
	made = call(admin, "POST", "/v1/subscribers", subscriber, 200)["subscriber"].(map[string]any)
	if _, shown := made["roleId"]; shown {
		t.Fatalf("the response shows the role ID: %v", made)
	}
	path, roleName = "/v1/subscribers/"+made["subscriberId"].(string), strings.TrimPrefix(made["roleArn"].(string), "arn:aws:iam::000000000000:role/")
	call(admin, "POST", path+"/notification", `{"configuration":{"sqsNotificationConfiguration":{}}}`, 200)
	if err := errors.Join(roles.DeletePolicy(t.Context(), roleName, slRolePolicy), roles.Delete(t.Context(), roleName)); err != nil {
		t.Fatal(err)
	}
	other, err := roles.Create(t.Context(), roleName, role.AssumeRolePolicyDocument, "someone else's", 3600)
	if err != nil {
		t.Fatal(err)
	}
	call("maker", "PUT", path, `{"subscriberName":"renamed"}`, 403)
	call(admin, "PUT", path, `{"subscriberIdentity":{"principal":"444455556666","externalId":"new-ext"}}`, 400)
	call(admin, "DELETE", path+"/notification", "", 200)
	call(admin, "POST", path+"/notification", `{"configuration":{"sqsNotificationConfiguration":{}}}`, 400)
	call(admin, "POST", "/v1/datalake/delete", `{"regions":["us-east-1"]}`, 200)
	lake = call(admin, "POST", "/v1/datalake", `{"configurations":[{"region":"us-east-1"}],"metaStoreManagerRoleArn":"arn:aws:iam::000000000000:role/meta"}`, 200)
	call(admin, "DELETE", path, "", 200)
	if now, err := roles.Get(t.Context(), roleName); err != nil || now != other {
		t.Fatalf("the other role changed: %+v, want %+v (%v)", now, other, err)
	}
	access("s3:GetObject", bucket+"/"+key, "implicitDeny")
	access("s3:GetObject", lake["dataLakes"].([]any)[0].(map[string]any)["s3BucketArn"].(string)+"/"+key, "implicitDeny")

	// The same holds for a queue: one that Security Lake did not make stays, and
	// is not taken over.
	queueName := func(made map[string]any) string {
		return strings.TrimPrefix(made["roleArn"].(string), "arn:aws:iam::000000000000:role/") + "-Main-Queue"
	}
	const notify = `{"configuration":{"sqsNotificationConfiguration":{}}}`
	own := SQSQueue{VisibilityTimeout: 30, RetentionSeconds: 345600} // the attributes that Security Lake gives
	stays := func(name string) {
		t.Helper()
		if _, err := queues.GetQueue("us-east-1", name); err != nil {
			t.Fatalf("the other queue is gone: %v", err)
		}
	}
	made = call(admin, "POST", "/v1/subscribers", subscriber, 200)["subscriber"].(map[string]any)
	path, own.Name = "/v1/subscribers/"+made["subscriberId"].(string), queueName(made)
	call(admin, "POST", path+"/notification", notify, 200)
	delivered := func(want int) {
		t.Helper()
		now = now.Add(time.Minute)
		engine.DeliverSecurityLake(t.Context())
		if got, err := queues.Receive("us-east-1", own, 10, 30); err != nil || len(got) != want {
			t.Fatalf("the queue got %d notifications, want %d (%v)", len(got), want, err)
		}
	}
	delivered(1)
	if err := queues.DeleteQueue("us-east-1", own.Name); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // The store keeps the time of creation to the millisecond.
	if _, err := queues.CreateQueue("us-east-1", own); err != nil {
		t.Fatal(err)
	}
	call(admin, "PUT", path, `{"subscriberName":"renamed"}`, 200)
	delivered(0)
	call(admin, "DELETE", path+"/notification", "", 200)
	stays(own.Name)
	call(admin, "POST", path+"/notification", notify, 400)
	call(admin, "DELETE", path, "", 200)
	stays(own.Name)

	// A notification that appears after the permission check is not deleted
	// without one.
	made = call(admin, "POST", "/v1/subscribers", subscriber, 200)["subscriber"].(map[string]any)
	path = "/v1/subscribers/" + made["subscriberId"].(string)
	policy, _ = core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["securitylake:*","iam:DeleteRolePolicy"],"Resource":"*"}]}`))
	if err := identities.Set("maker", policy); err != nil {
		t.Fatal(err)
	}
	during = func(action string) {
		if action == "iam:DeleteRolePolicy" {
			during = nil
			call(admin, "POST", path+"/notification", notify, 200)
		}
	}
	call("maker", "DELETE", path, "", 409)
	stays(queueName(made))
	call("maker", "DELETE", path, "", 403)
	call(admin, "DELETE", path, "", 200)
	if _, err := queues.GetQueue("us-east-1", queueName(made)); !errors.Is(err, errQueueMissing) {
		t.Fatalf("the queue of a deleted subscriber is still there: %v", err)
	}
}
