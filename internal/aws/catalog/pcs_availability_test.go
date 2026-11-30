package catalog

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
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

func TestPCSNativeUnavailableAdmissionPreservesConfiguration(t *testing.T) {
	h, peer := newPCSHarness(t), newPCSHarness(t)
	clusterInput := map[string]any{"clusterName": "pending", "scheduler": map[string]any{"type": "SLURM", "version": "24.11"}, "size": "SMALL", "networking": map[string]any{"subnetIds": []any{"subnet-0a1b2c3d"}}}
	created := h.json1("pcs", "CreateCluster", clusterInput)
	expect(t, created, 200, "")
	parent := str(created.body["cluster"].(map[string]any)["id"])
	expect(t, peer.json1("pcs", "CreateCluster", clusterInput), 200, "")
	groupInput := map[string]any{"clusterIdentifier": parent, "computeNodeGroupName": "historical", "subnetIds": []any{"subnet-0a1b2c3d"}, "instanceConfigs": []any{map[string]any{"instanceType": "c6i.large"}}, "scalingConfiguration": map[string]any{"minInstanceCount": 0, "maxInstanceCount": 2}, "customLaunchTemplate": map[string]any{"id": "lt-0123456789abcdef0", "version": "1"}, "iamInstanceProfileArn": "arn:aws:iam::000000000000:instance-profile/pcs"}
	group := str(pcsStoredConfiguration(t, h, "CreateComputeNodeGroup", groupInput)["computeNodeGroup"].(map[string]any)["id"])
	refs := []any{map[string]any{"computeNodeGroupId": group}}
	savedSettings := map[string]any{"slurmCustomSettings": []any{map[string]any{"parameterName": "PriorityTier", "parameterValue": "1"}}}
	queueInput := map[string]any{"clusterIdentifier": parent, "queueName": "historical", "computeNodeGroupConfigurations": refs, "slurmConfiguration": savedSettings}
	queue := str(pcsStoredConfiguration(t, h, "CreateQueue", queueInput)["queue"].(map[string]any)["id"])
	// Admission probes use distinct unused names, so an old duplicate-name
	// refusal cannot accidentally satisfy the provisioning oracle.
	groupInput["computeNodeGroupName"] = "new-admission"
	queueInput["queueName"] = "new-admission"
	before, other := groupCatalogFrame(t, h.db), groupCatalogFrame(t, peer.db)
	cases := []struct {
		operation string
		input     map[string]any
	}{
		{"CreateComputeNodeGroup", groupInput},
		{"CreateQueue", queueInput},
		{"UpdateComputeNodeGroup", map[string]any{"clusterIdentifier": parent, "computeNodeGroupIdentifier": group, "amiId": "ami-0123"}},
		{"UpdateQueue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue, "computeNodeGroupConfigurations": refs}},
	}
	for _, test := range cases {
		t.Run(test.operation, func(t *testing.T) {
			h.policy.deny["pcs:"+test.operation] = true
			expect(t, h.json1("pcs", test.operation, test.input), 403, "AccessDeniedException")
			delete(h.policy.deny, "pcs:"+test.operation)
			response := h.json1("pcs", test.operation, test.input)
			expect(t, response, 400, "ConflictException")
			if response.body["resourceId"] != parent || response.body["resourceType"] != "cluster" || str(response.body["message"]) == "" {
				t.Fatalf("invalid conflict shape: %v", response.body)
			}
			if !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) || !reflect.DeepEqual(other, groupCatalogFrame(t, peer.db)) {
				t.Fatal("refused admission changed committed configuration")
			}
		})
	}
	for _, missing := range []struct {
		operation, kind string
		input           map[string]any
	}{
		{"CreateQueue", "computeNodeGroup", map[string]any{"clusterIdentifier": parent, "queueName": "missing-reference", "computeNodeGroupConfigurations": []any{map[string]any{"computeNodeGroupId": "pcs_missing"}}}},
		{"UpdateQueue", "queue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": "pcs_missing", "computeNodeGroupConfigurations": refs}},
		{"UpdateComputeNodeGroup", "computeNodeGroup", map[string]any{"clusterIdentifier": parent, "computeNodeGroupIdentifier": "pcs_missing", "amiId": "ami-0123"}},
		{"CreateQueue", "cluster", map[string]any{"clusterIdentifier": "pcs_missing", "queueName": "missing-parent", "computeNodeGroupConfigurations": refs}},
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
	changedSettings := map[string]any{"slurmCustomSettings": []any{map[string]any{"parameterName": "PriorityTier", "parameterValue": "2"}}}
	for _, includeEmptyAssociations := range []bool{false, true} {
		body := map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue, "slurmConfiguration": changedSettings}
		if includeEmptyAssociations {
			body["computeNodeGroupConfigurations"] = []any{}
		}
		response := h.json1("pcs", "UpdateQueue", body)
		expect(t, response, 400, "ConflictException")
		if response.body["resourceId"] != parent || response.body["resourceType"] != "cluster" {
			t.Fatalf("queue configuration refusal did not identify the parent: %v", response.body)
		}
		if !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) || !reflect.DeepEqual(other, groupCatalogFrame(t, peer.db)) {
			t.Fatal("refused queue settings changed committed configuration")
		}
	}
	// A pending scheduler must not block authorized removal of only the old association.
	detach := map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue, "computeNodeGroupConfigurations": []any{}, "clientToken": "detach-saved"}
	h.policy.deny["pcs:UpdateQueue"] = true
	expect(t, h.json1("pcs", "UpdateQueue", detach), 403, "AccessDeniedException")
	delete(h.policy.deny, "pcs:UpdateQueue")
	if !reflect.DeepEqual(before, groupCatalogFrame(t, h.db)) {
		t.Fatal("denied queue detachment changed committed configuration")
	}
	expect(t, h.json1("pcs", "UpdateQueue", detach), 200, "")
	got := h.json1("pcs", "GetQueue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue})
	expect(t, got, 200, "")
	if !reflect.DeepEqual(got.body["queue"].(map[string]any)["slurmConfiguration"], savedSettings) {
		t.Fatalf("detachment changed saved queue settings: %v", got.body)
	}
	if entries, ok := got.body["queue"].(map[string]any)["computeNodeGroupConfigurations"].([]any); !ok || len(entries) != 0 {
		t.Fatalf("detach not persisted: %v", got.body)
	}
	expect(t, h.json1("pcs", "DeleteComputeNodeGroup", map[string]any{"clusterIdentifier": parent, "computeNodeGroupIdentifier": group}), 200, "")
	expect(t, h.json1("pcs", "DeleteQueue", map[string]any{"clusterIdentifier": parent, "queueIdentifier": queue}), 200, "")
	expect(t, h.json1("pcs", "DeleteCluster", map[string]any{"clusterIdentifier": parent}), 200, "")
	if !reflect.DeepEqual(other, groupCatalogFrame(t, peer.db)) {
		t.Fatal("cleanup changed peer")
	}
}
