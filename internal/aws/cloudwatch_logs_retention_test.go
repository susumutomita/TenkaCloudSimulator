package aws

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLogGroupsKeepEventsForTheirRetention(t *testing.T) {
	_, s := newLogsTest(t)
	seedLogs(t, s, "group", "stream")
	seedLogs(t, s, "kept", "stream")
	asked := ""
	call := func(op, body string, status int) string {
		t.Helper()
		w := logsHTTP(s, op, body, func(action, resource string) error { asked = action + " " + resource; return nil })
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", op, body, w.Code, w.Body)
		}
		return w.Body.String()
	}
	for _, body := range []string{
		`{"logGroupName":"group"}`, `{"logGroupName":"group","retentionInDays":2}`, `{"logGroupName":"group","retentionInDays":0}`, `{"logGroupName":"group","retentionInDays":-1}`,
		`{"logGroupName":"group","retentionInDays":"1"}`, `{"logGroupName":"group","retentionInDays":1.5}`, `{"logGroupName":"group","retentionInDays":null}`,
		`{"logGroupName":"group","retentionInDays":1,"other":1}`, `{"logGroupName":"missing","retentionInDays":1}`,
	} {
		call("PutRetentionPolicy", body, 400)
	}
	call("DeleteRetentionPolicy", `{"logGroupName":"missing"}`, 400)
	call("DeleteRetentionPolicy", `{"logGroupName":"group","retentionInDays":1}`, 400)

	now := s.now()
	day := int64(24 * time.Hour / time.Millisecond)
	for _, group := range []string{"group", "kept"} {
		if _, err := s.PutEvents(t.Context(), "us-east-1", group, "stream", []LogsInputEvent{{now.UnixMilli() - 3*day, "old"}}); err != nil {
			t.Fatal(err)
		}
	}
	if body := call("PutRetentionPolicy", `{"logGroupName":"group","retentionInDays":3}`, 200); body != "" && strings.TrimSpace(body) != "{}" || asked != "logs:PutRetentionPolicy arn:aws:logs:us-east-1:000000000000:log-group:group" {
		t.Fatalf("answer %q, authorized %q", body, asked)
	}
	if groups := call("DescribeLogGroups", `{}`, 200); strings.Count(groups, `"retentionInDays":3`) != 1 || strings.Count(groups, "retentionInDays") != 1 {
		t.Fatalf("groups: %s", groups)
	}
	messages := func(group string) (all string) {
		t.Helper()
		page := call("GetLogEvents", `{"logGroupName":"`+group+`","logStreamName":"stream","startFromHead":true}`, 200)
		for _, message := range []string{"old", "edge", "new"} {
			if strings.Contains(page, `"message":"`+message+`"`) {
				all += message + " "
			}
		}
		return all
	}
	if err := s.ExpireEvents(t.Context()); err != nil || messages("group") != "old " {
		t.Fatalf("an event of exactly three days must stay: %q %v", messages("group"), err)
	}
	s.now = func() time.Time { return now.Add(time.Millisecond) }
	if err := s.ExpireEvents(t.Context()); err != nil || messages("group") != "" || messages("kept") != "old " {
		t.Fatalf("group %q, group without retention %q: %v", messages("group"), messages("kept"), err)
	}
	// A new event that is already older than the retention is refused, by itself.
	put := func(first int64) string {
		return call("PutLogEvents", fmt.Sprintf(`{"logGroupName":"group","logStreamName":"stream","logEvents":[{"timestamp":%d,"message":"expired"},{"timestamp":%d,"message":"edge"}]}`, first, first+1), 200)
	}
	if answer := put(now.UnixMilli() - 3*day); !strings.Contains(answer, `"expiredLogEventEndIndex":1`) || strings.Contains(answer, "tooOld") || messages("group") != "edge " {
		t.Fatalf("ingestion: %s, stored %q", answer, messages("group"))
	}
	call("DeleteRetentionPolicy", `{"logGroupName":"group"}`, 200)
	if asked != "logs:DeleteRetentionPolicy arn:aws:logs:us-east-1:000000000000:log-group:group" || strings.Contains(call("DescribeLogGroups", `{}`, 200), "retentionInDays") {
		t.Fatalf("the retention stayed; authorized %q", asked)
	}
	s.now = func() time.Time { return now.Add(24 * time.Hour) }
	if err := s.ExpireEvents(t.Context()); err != nil || messages("group") != "edge " {
		t.Fatalf("without retention: %q %v", messages("group"), err)
	}
	denied := logsHTTP(s, "PutRetentionPolicy", `{"logGroupName":"group","retentionInDays":1}`, func(string, string) error { return logsFailure{"AccessDeniedException", "no"} })
	if denied.Code != 400 && denied.Code != 403 || strings.Contains(call("DescribeLogGroups", `{}`, 200), "retentionInDays") {
		t.Fatalf("a denied call: %d", denied.Code)
	}
}

func TestAStackDeclaresALogGroup(t *testing.T) {
	db, logs := newLogsTest(t)
	stacks, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	const template = `
Resources:
  Named:
    Type: AWS::Logs::LogGroup
    Properties: {LogGroupName: !Sub "/aws/lambda/${AWS::StackName}-cleanup", RetentionInDays: 1, LogGroupClass: STANDARD}
  Generated: {Type: AWS::Logs::LogGroup}
Outputs:
  Name: {Value: !Ref Named}
  Arn: {Value: !GetAtt Named.Arn}
  Generated: {Value: !Ref Generated}
`
	record, err := compileStack("us-east-1", "tide", template, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	generated := record.Outputs["Generated"]
	if record.Outputs["Name"] != "/aws/lambda/tide-cleanup" || record.Outputs["Arn"] != "arn:aws:logs:us-east-1:000000000000:log-group:/aws/lambda/tide-cleanup:*" || !strings.HasPrefix(generated, "tide-Generated-") {
		t.Fatalf("outputs: %v", record.Outputs)
	}
	const arn = "arn:aws:logs:us-east-1:000000000000:log-group:"
	for _, tc := range []struct {
		deleting bool
		want     string
	}{
		{false, "logs:CreateLogGroup " + arn + "/aws/lambda/tide-cleanup,logs:PutRetentionPolicy " + arn + "/aws/lambda/tide-cleanup,logs:CreateLogGroup " + arn + generated},
		{true, "logs:DeleteLogGroup " + arn + "/aws/lambda/tide-cleanup,logs:DeleteLogGroup " + arn + generated},
	} {
		var asked []string
		if err := stackResourcePermissions(record, tc.deleting, func(action, resource string) error {
			asked = append(asked, action+" "+resource)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, want := range strings.Split(tc.want, ",") {
			if !strings.Contains(strings.Join(asked, ",")+",", want+",") {
				t.Errorf("deleting %t did not ask for %s: %v", tc.deleting, want, asked)
			}
		}
		if len(asked) != strings.Count(tc.want, ",")+1 {
			t.Errorf("deleting %t asked for %v", tc.deleting, asked)
		}
	}
	list := func() string {
		w := logsHTTP(logs, "DescribeLogGroups", `{}`, func(string, string) error { return nil })
		return w.Body.String()
	}
	// The stack does not adopt a group, and leaves nothing behind.
	if err = logs.CreateGroup(t.Context(), "us-east-1", "/aws/lambda/tide-cleanup"); err != nil {
		t.Fatal(err)
	}
	var refused ssmFailure
	if err = stacks.Create(record); !errors.As(err, &refused) || refused.code != "AlreadyExistsException" || strings.Contains(list(), generated) || strings.Contains(list(), "retentionInDays") {
		t.Fatalf("an existing group: %v, groups %s", err, list())
	}
	if err = logs.DeleteGroup(t.Context(), "us-east-1", "/aws/lambda/tide-cleanup"); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	if got := list(); strings.Count(got, `"retentionInDays":1`) != 1 || strings.Count(got, `"logGroupName"`) != 2 {
		t.Fatalf("groups of the stack: %s", got)
	}
	// A group that its owner already deleted does not stop the deletion, and one
	// that was created again under the name goes with the stack.
	for _, name := range []string{generated, "/aws/lambda/tide-cleanup"} {
		if err = logs.DeleteGroup(t.Context(), "us-east-1", name); err != nil {
			t.Fatal(err)
		}
	}
	if err = logs.CreateGroup(t.Context(), "us-east-1", "/aws/lambda/tide-cleanup"); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete("us-east-1", "tide"); err != nil || strings.Contains(list(), "logGroupName") {
		t.Fatalf("deletion: %v, groups %s", err, list())
	}

	for old, replacements := range map[string][]string{
		"RetentionInDays: 1,":                   {"RetentionInDays: 2,", "RetentionInDays: soon,", "RetentionInDays: 1, KmsKeyId: key,", "RetentionInDays: 1, Tags: [{Key: a, Value: b}],"},
		"LogGroupClass: STANDARD":               {"LogGroupClass: INFREQUENT_ACCESS"},
		"/aws/lambda/${AWS::StackName}-cleanup": {"tide cleanup"},
		"!GetAtt Named.Arn":                     {"!GetAtt Named.Name"},
	} {
		for _, replacement := range replacements {
			if strings.Count(template, old) != 1 {
				t.Fatalf("the template does not hold %q once", old)
			}
			if _, err := compileStack("us-east-1", "tide", strings.Replace(template, old, replacement, 1), nil, ""); err == nil {
				t.Errorf("a stack accepted %q", replacement)
			}
		}
	}
}
