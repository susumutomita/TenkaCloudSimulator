package catalog

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// pcsStoredConfiguration deliberately enters below execute's native availability
// boundary. It creates historical configuration for cleanup/storage tests, not
// evidence that an AWS PCS scheduler or a compute group was provisioned.
func pcsStoredConfiguration(t *testing.T, h *harness, operation string, input map[string]any) map[string]any {
	t.Helper()
	out, err := pcsStorageMutation(h, context.Background(), operation, input)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// pcsStorageMutation exercises the catalog persistence component below the AWS
// availability boundary. It does not mint a successful HTTP response.
func pcsStorageMutation(h *harness, ctx context.Context, operation string, input map[string]any) (map[string]any, error) {
	b := h.binding("pcs")
	official := b.model.Operations[operation]
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	raw, err := decodeJSONObject(data)
	if err != nil {
		return nil, err
	}
	decoded, err := (&decoder{model: b.model}).decode(official.Input, raw, official.Input, 0)
	if err != nil {
		return nil, err
	}
	q := &request{e: h.engine, b: b, op: b.ops[operation], official: official, region: "us-east-1", principal: h.engine.cfg.DefaultPrincipal, input: decoded.(map[string]any), ctx: ctx, w: httptest.NewRecorder()}
	if q.op.Check != nil {
		if err := q.op.Check(q.input); err != nil {
			return nil, err
		}
	}
	// The engine clock moves on by one creation interval, so that earlier
	// fixtures have finished creating.
	h.now = h.now.Add(pcsSettleInterval)
	defer func() { h.now = h.now.Add(pcsSettleInterval) }()
	switch q.op.Kind {
	case Create:
		return q.create(0)
	case Update:
		return q.update()
	case Delete:
		return q.remove()
	default:
		panic("not a storage mutation")
	}
}

func pcsNativeCluster(t *testing.T, h *harness, name string) string {
	t.Helper()
	created := h.json1("pcs", "CreateCluster", map[string]any{"clusterName": name, "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL", "networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}})
	expect(t, created, 200, "")
	return str(created.body["cluster"].(map[string]any)["id"])
}

func pcsGroupInput(cluster, name string) map[string]any {
	return map[string]any{"clusterIdentifier": cluster, "computeNodeGroupName": name, "subnetIds": []any{"subnet-0a1b2c3d"}, "instanceConfigs": []any{map[string]any{"instanceType": "c6i.large"}}, "scalingConfiguration": map[string]any{"minInstanceCount": 0, "maxInstanceCount": 2}, "customLaunchTemplate": map[string]any{"id": "lt-0123456789abcdef0", "version": "1"}, "iamInstanceProfileArn": "arn:aws:iam::000000000000:instance-profile/pcs"}
}

// A resource is CREATING for the creation interval on the engine clock. While
// its cluster is CREATING it admits no group or queue, and while a group or
// queue is CREATING it cannot be updated. Refusals change nothing.
func TestPCSCreatingResourcesRefuseAdmissionUntilActive(t *testing.T) {
	h, peer := newPCSHarness(t), newPCSHarness(t)
	parent := pcsNativeCluster(t, h, "pending")
	pcsNativeCluster(t, peer, "pending")
	before, other := groupCatalogFrame(t, h.db), groupCatalogFrame(t, peer.db)
	h.now = h.now.Add(pcsSettleInterval - time.Millisecond)
	refs := []any{map[string]any{"computeNodeGroupId": "pcs_anything"}}
	for _, test := range []struct {
		operation string
		input     map[string]any
	}{
		{"CreateComputeNodeGroup", pcsGroupInput(parent, "early")},
		{"CreateQueue", map[string]any{"clusterIdentifier": parent, "queueName": "early", "computeNodeGroupConfigurations": refs}},
	} {
		t.Run(test.operation, func(t *testing.T) {
			h.policy.deny["pcs:"+test.operation] = true
			expect(t, h.json1("pcs", test.operation, test.input), 403, "AccessDeniedException")
			delete(h.policy.deny, "pcs:"+test.operation)
			response := h.json1("pcs", test.operation, test.input)
			expect(t, response, 400, "ConflictException")
			if response.body["resourceId"] != parent || response.body["resourceType"] != "cluster" || !strings.Contains(str(response.body["message"]), "CREATING") {
				t.Fatalf("invalid conflict shape: %v", response.body)
			}
		})
	}
	got := h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": parent})
	if got.body["cluster"].(map[string]any)["status"] != "CREATING" || !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) || !reflect.DeepEqual(other, groupCatalogFrame(t, peer.db)) {
		t.Fatal("refused admission or a read changed committed configuration")
	}
	h.now = h.now.Add(time.Millisecond)
	got = h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": parent})
	if status := got.body["cluster"].(map[string]any); status["status"] != "ACTIVE" || status["modifiedAt"] == status["createdAt"] {
		t.Fatalf("cluster not ACTIVE once its interval elapsed: %v", status)
	}
	if !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) {
		t.Fatal("a read stored the lifecycle change")
	}

	made := h.json1("pcs", "CreateComputeNodeGroup", pcsGroupInput(parent, "fresh"))
	expect(t, made, 200, "")
	group := str(made.body["computeNodeGroup"].(map[string]any)["id"])
	queue := h.json1("pcs", "CreateQueue", map[string]any{"clusterIdentifier": parent, "queueName": "fresh", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": group}}})
	expect(t, queue, 200, "")
	qid := str(queue.body["queue"].(map[string]any)["id"])
	creating := map[string]map[string]any{
		"UpdateComputeNodeGroup": {"clusterIdentifier": parent, "computeNodeGroupIdentifier": group, "amiId": "ami-0123"},
		"UpdateQueue":            {"clusterIdentifier": parent, "queueIdentifier": qid, "computeNodeGroupConfigurations": []any{}},
		"UpdateCluster":          {"clusterIdentifier": parent, "slurmConfiguration": map[string]any{"scaleDownIdleTimeInSeconds": 60}},
	}
	frame := groupCatalogFrame(t, h.db)
	for operation, input := range creating {
		response := h.json1("pcs", operation, input)
		expect(t, response, 400, "ConflictException")
		if !strings.Contains(str(response.body["message"]), "CREATING") || response.body["resourceId"] == nil {
			t.Fatalf("%s: %v", operation, response.body)
		}
	}
	if !reflect.DeepEqual(frame, groupCatalogFrame(t, h.db)) {
		t.Fatal("refused updates changed committed configuration")
	}
	h.now = h.now.Add(pcsSettleInterval)
	for operation, input := range creating {
		expect(t, h.json1("pcs", operation, input), 200, "")
	}
}

func TestPCSRefusedLookupsAndValidationChangeNothing(t *testing.T) {
	h, peer := newPCSHarness(t), newPCSHarness(t)
	parent := pcsNativeCluster(t, h, "stable")
	pcsNativeCluster(t, peer, "stable")
	h.now = h.now.Add(pcsSettleInterval)
	group := str(h.json1("pcs", "CreateComputeNodeGroup", pcsGroupInput(parent, "stable")).body["computeNodeGroup"].(map[string]any)["id"])
	h.now = h.now.Add(pcsSettleInterval)
	refs := []any{map[string]any{"computeNodeGroupId": group}}
	queue := str(h.json1("pcs", "CreateQueue", map[string]any{"clusterIdentifier": parent, "queueName": "stable", "computeNodeGroupConfigurations": refs}).body["queue"].(map[string]any)["id"])
	h.now = h.now.Add(pcsSettleInterval)
	before, other := groupCatalogFrame(t, h.db), groupCatalogFrame(t, peer.db)
	for _, missing := range []struct {
		operation, kind string
		input           map[string]any
	}{
		{"CreateQueue", "computeNodeGroup", map[string]any{"clusterIdentifier": parent, "queueName": "missing-reference", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": "pcs_missing"}}}},
		{"UpdateQueue", "queue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": "pcs_missing", "computeNodeGroupConfigurations": refs}},
		{"UpdateComputeNodeGroup", "computeNodeGroup", map[string]any{"clusterIdentifier": parent, "computeNodeGroupIdentifier": "pcs_missing", "amiId": "ami-0123"}},
		{"CreateQueue", "cluster", map[string]any{"clusterIdentifier": "pcs_missing", "queueName": "missing-parent", "computeNodeGroupConfigurations": refs}},
		{"UpdateCluster", "cluster", map[string]any{"clusterIdentifier": "pcs_missing", "slurmConfiguration": map[string]any{"scaleDownIdleTimeInSeconds": 60}}},
	} {
		h.policy.deny["pcs:"+missing.operation] = true
		denied := h.json1("pcs", missing.operation, missing.input)
		expect(t, denied, 403, "AccessDeniedException")
		if denied.body["resourceId"] != nil || denied.body["resourceType"] != nil {
			t.Fatal("denied lookup disclosed resource detail")
		}
		delete(h.policy.deny, "pcs:"+missing.operation)
		result := h.json1("pcs", missing.operation, missing.input)
		expect(t, result, 400, "ResourceNotFoundException")
		if result.body["resourceId"] != "pcs_missing" || result.body["resourceType"] != missing.kind {
			t.Fatal("missing modeled resource detail", result.body)
		}
	}
	malformed := h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue, "unsupported": "value"})
	expect(t, malformed, 400, "ValidationException")
	if malformed.body["reason"] != "other" {
		t.Fatal("unmodeled validation reason", malformed.body)
	}
	if !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) || !reflect.DeepEqual(other, groupCatalogFrame(t, peer.db)) {
		t.Fatal("refused lookup/validation changed stored configuration")
	}
	expect(t, h.json1("pcs", "UpdateQueue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue, "slurmConfiguration": map[string]any{"slurmCustomSettings": []any{map[string]any{"parameterName": "PriorityTier", "parameterValue": "2"}}}}), 200, "")
	got := h.json1("pcs", "GetQueue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue})
	if got.body["queue"].(map[string]any)["slurmConfiguration"] == nil {
		t.Fatal("queue settings not stored")
	}
	for _, step := range []map[string]any{
		{"op": "DeleteQueue", "in": map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue}},
		{"op": "DeleteComputeNodeGroup", "in": map[string]any{"clusterIdentifier": parent, "computeNodeGroupIdentifier": group}},
		{"op": "DeleteCluster", "in": map[string]any{"clusterIdentifier": parent}},
	} {
		expect(t, h.json1("pcs", str(step["op"]), step["in"].(map[string]any)), 200, "")
	}
	if !reflect.DeepEqual(other, groupCatalogFrame(t, peer.db)) {
		t.Fatal("cleanup changed peer")
	}
}
