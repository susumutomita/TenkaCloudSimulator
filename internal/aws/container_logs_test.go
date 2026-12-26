package aws

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Streams of AWS Batch jobs and AWS App Runner services replace their oldest;
// those of Amazon ECS tasks stay.
func TestLogsOfContainersKeepTheStreamsOfTasks(t *testing.T) {
	db, logs := newLogsTest(t)
	fine := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	roles, err := NewIAMRoleStore(db.Database())
	fine(err)
	_, err = roles.Create(t.Context(), "run", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ecs-tasks.amazonaws.com"}}]}`, "", 3600)
	fine(err)
	fine(roles.PutPolicy(t.Context(), "run", "logs", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogStream","logs:PutLogEvents"],"Resource":"*"}]}`))
	put := func(to catalog.ContainerLog) error {
		tx, err := db.Database().BeginTx(t.Context(), nil)
		fine(err)
		defer tx.Rollback()
		to.Region, to.Role = "us-east-1", "arn:aws:iam::000000000000:role/run"
		if err := logs.putContainerLog(t.Context(), tx, to); err != nil {
			return err
		}
		return tx.Commit()
	}
	job := func(i int) string { return fmt.Sprintf("job/default/%032x", i) }
	for i := range batchLogStreams {
		fine(put(catalog.ContainerLog{Group: "/aws/batch/job", Stream: job(i), CreateGroup: true, ServiceLinked: true}))
	}
	var refused *catalog.EventDeliveryFailure
	if err := put(catalog.ContainerLog{Group: "/tasks", Stream: job(0), CreateGroup: true}); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "logs:CreateLogGroup") {
		t.Fatalf("a group was created without permission: %v", err)
	}
	fine(logs.CreateGroup(t.Context(), "us-east-1", "/tasks"))
	tasks := [][2]string{{"/tasks", job(0)}, {"/aws/batch/job", "run/app/" + strings.Repeat("a", 32)}}
	for _, task := range tasks {
		fine(put(catalog.ContainerLog{Group: task[0], Stream: task[1]}))
	}
	fine(put(catalog.ContainerLog{Group: "/aws/batch/job", Stream: job(batchLogStreams), CreateGroup: true, ServiceLinked: true}))
	for _, task := range tasks {
		fine(put(catalog.ContainerLog{Group: task[0], Stream: task[1], Messages: []string{"kept"}}))
	}
	fine(put(catalog.ContainerLog{Group: "/aws/batch/job", Stream: job(1), Messages: []string{"kept"}}))
	if err := put(catalog.ContainerLog{Group: "/aws/batch/job", Stream: job(0), Messages: []string{"gone"}}); !errors.As(err, &refused) {
		t.Fatalf("the oldest stream of a job is still there: %v", err)
	}

	// A service with log groups of its own needs no role. Its newest groups,
	// streams and events stay, and those of others are not touched.
	for _, owned := range []struct {
		group, stream string
		keep          serviceLogs
	}{
		{"/aws/apprunner/web/%032x/application", "instance/%032x", appRunnerLogs},
		{"/aws/m2/%010x/BatchJobLogs", "PAYJOB/%026x", mainframeLogs},
	} {
		service := func(i, stream int, messages ...string) {
			t.Helper()
			fine(put(catalog.ContainerLog{Group: fmt.Sprintf(owned.group, i), Stream: fmt.Sprintf(owned.stream, stream), ServiceOwned: true, Messages: messages}))
		}
		for i := range owned.keep.groups + 1 {
			service(i, 0, "old")
		}
		newest := owned.keep.groups
		for stream := range owned.keep.streams + 1 {
			service(newest, stream, slices.Repeat([]string{strings.Repeat("x", 1000)}, 500)...)
		}
		var groups, streams, events, others int
		prefix, _, _ := strings.Cut(owned.group, "%")
		fine(db.Database().QueryRow(`SELECT (SELECT count(*) FROM aws_logs_groups WHERE name GLOB ?2), (SELECT count(*) FROM aws_logs_streams WHERE group_name=?1),
 (SELECT count(*) FROM aws_logs_events WHERE group_name=?1), (SELECT count(*) FROM aws_logs_groups WHERE name IN ('/tasks','/aws/batch/job'))`, fmt.Sprintf(owned.group, newest), prefix+"*").Scan(&groups, &streams, &events, &others))
		if groups != owned.keep.groups || streams != owned.keep.streams || events != min(owned.keep.events, owned.keep.bytes/1000) || others != 2 {
			t.Fatalf("%s: %d groups, %d streams, %d events, %d other groups", owned.group, groups, streams, events, others)
		}
	}
}
