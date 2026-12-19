package catalog

import (
	"strconv"
	"strings"
	"testing"
)

// ecsSnapshot is every stored ECS row with its document, tags and generation.
func ecsSnapshot(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query("SELECT kind, arn, document, tags, generation FROM aws_catalog_resources WHERE service='ecs' ORDER BY arn")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var kind, arn, document, tags string
		var generation int64
		if err := rows.Scan(&kind, &arn, &document, &tags, &generation); err != nil {
			t.Fatal(err)
		}
		b.WriteString(kind + "|" + arn + "|" + document + "|" + tags + "|" + strconv.FormatInt(generation, 10) + "\n")
	}
	return b.String()
}

// Every refusal below answers its documented status and code and leaves
// every stored ECS row unchanged.
func TestECSRefusalsAnswerTheirCodeAndChangeNoRow(t *testing.T) {
	h, _ := ecsFixture(t)
	expect(t, h.json1("ecs", "CreateService", ecsService(nil)), 200, "")
	task := ecsTask(t, h.json1("ecs", "RunTask", ecsRun(nil)))["taskArn"].(string)
	before := ecsSnapshot(t, h)
	cases := []struct {
		name, op string
		in       map[string]any
		deny     string
		status   int
		code     string
	}{
		{"create service control character", "CreateService", ecsService(map[string]any{"serviceName": "s2", "propagateTags": "NONE", "tags": []any{map[string]any{"key": "k", "value": "a\x01b"}}}), "", 400, "InvalidParameterException"},
		{"create service control character in network", "CreateService", ecsService(map[string]any{"serviceName": "s2", "networkConfiguration": map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{"subnet-\x00"}}}}), "", 400, "InvalidParameterException"},
		{"create service ECS Exec", "CreateService", ecsService(map[string]any{"serviceName": "s2", "enableExecuteCommand": true}), "", 400, "InvalidParameterException"},
		{"create service managed tags", "CreateService", ecsService(map[string]any{"serviceName": "s2", "enableECSManagedTags": true}), "", 400, "InvalidParameterException"},
		{"create service deployment alarms", "CreateService", ecsService(map[string]any{"serviceName": "s2", "deploymentConfiguration": map[string]any{"alarms": map[string]any{"alarmNames": []any{"a"}, "enable": true, "rollback": false}}}), "", 400, "InvalidParameterException"},
		{"create service reserved tag", "CreateService", ecsService(map[string]any{"serviceName": "s2", "tags": []any{map[string]any{"key": "aws:k", "value": "v"}}}), "", 400, "InvalidParameterException"},
		{"create service invalid cluster", "CreateService", ecsService(map[string]any{"serviceName": "s2", "cluster": "bad name"}), "", 400, "ClusterNotFoundException"},
		{"create service without network", "CreateService", ecsService(map[string]any{"serviceName": "s2", "networkConfiguration": nil}), "", 400, "InvalidParameterException"},
		{"update service control character", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "networkConfiguration": map[string]any{"awsvpcConfiguration": map[string]any{"subnets": []any{"a\x00"}}}}, "", 400, "InvalidParameterException"},
		{"update service ECS Exec", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "enableExecuteCommand": true}, "", 400, "InvalidParameterException"},
		{"update service managed tags", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "enableECSManagedTags": true}, "", 400, "InvalidParameterException"},
		{"update service denied", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "forceNewDeployment": true}, "ecs:UpdateService", 400, "AccessDeniedException"},
		{"update service denied on its ARN", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "forceNewDeployment": true}, "ecs:UpdateService arn:aws:ecs:us-east-1:000000000000:service/c1/api", 400, "AccessDeniedException"},
		{"update service unknown cluster", "UpdateService", map[string]any{"cluster": "ghost", "service": "api", "forceNewDeployment": true}, "", 400, "ClusterNotFoundException"},
		{"update service invalid cluster", "UpdateService", map[string]any{"cluster": "bad name", "service": "api"}, "", 400, "ClusterNotFoundException"},
		{"delete service denied", "DeleteService", map[string]any{"cluster": "c1", "service": "api"}, "ecs:DeleteService", 403, "AccessDeniedException"},
		{"delete service unknown cluster", "DeleteService", map[string]any{"cluster": "ghost", "service": "api"}, "", 400, "ClusterNotFoundException"},
		{"describe services unknown cluster", "DescribeServices", map[string]any{"cluster": "ghost", "services": []any{"api"}}, "", 400, "ClusterNotFoundException"},
		{"describe services invalid cluster", "DescribeServices", map[string]any{"cluster": "bad name", "services": []any{"api"}}, "", 400, "ClusterNotFoundException"},
		{"list services denied", "ListServices", map[string]any{"cluster": "c1"}, "ecs:ListServices", 403, "AccessDeniedException"},
		{"list services unknown cluster", "ListServices", map[string]any{"cluster": "ghost"}, "", 400, "ClusterNotFoundException"},
		{"list services invalid cluster", "ListServices", map[string]any{"cluster": "bad name"}, "", 400, "ClusterNotFoundException"},
		{"stop task control character", "StopTask", map[string]any{"cluster": "c1", "task": task, "reason": "a\x00b"}, "", 400, "InvalidParameterException"},
		{"stop task denied", "StopTask", map[string]any{"cluster": "c1", "task": task}, "ecs:StopTask", 403, "AccessDeniedException"},
		{"stop task invalid cluster", "StopTask", map[string]any{"cluster": "bad name", "task": task}, "", 400, "ClusterNotFoundException"},
		{"describe tasks invalid cluster", "DescribeTasks", map[string]any{"cluster": "bad name", "tasks": []any{task}}, "", 400, "ClusterNotFoundException"},
		{"describe tasks unknown cluster", "DescribeTasks", map[string]any{"cluster": "ghost", "tasks": []any{task}}, "", 400, "ClusterNotFoundException"},
		{"list tasks invalid cluster", "ListTasks", map[string]any{"cluster": "bad name"}, "", 400, "ClusterNotFoundException"},
		{"list tasks unknown cluster", "ListTasks", map[string]any{"cluster": "ghost"}, "", 400, "ClusterNotFoundException"},
		{"run task invalid cluster", "RunTask", ecsRun(map[string]any{"cluster": "bad name"}), "", 400, "ClusterNotFoundException"},
	}
	for _, c := range cases {
		h.policy.deny = map[string]bool{}
		if c.deny != "" {
			h.policy.deny[c.deny] = true
		}
		r := h.json1("ecs", c.op, c.in)
		if r.status != c.status || r.code() != c.code {
			t.Fatalf("%s: want %d %s, got %d %s", c.name, c.status, c.code, r.status, r.raw)
		}
		if after := ecsSnapshot(t, h); after != before {
			t.Fatalf("%s changed stored rows:\n%s\nwant\n%s", c.name, after, before)
		}
	}
	h.policy.deny = map[string]bool{}
	// The same requests succeed once the refused member is removed or allowed.
	expect(t, h.json1("ecs", "UpdateService", map[string]any{"cluster": "c1", "service": "api", "enableExecuteCommand": false, "enableECSManagedTags": false}), 200, "")
	expect(t, h.json1("ecs", "StopTask", map[string]any{"cluster": "c1", "task": task, "reason": "a\tb"}), 200, "")
	expect(t, h.json1("ecs", "DeleteService", map[string]any{"cluster": "c1", "service": "api"}), 200, "")
}
