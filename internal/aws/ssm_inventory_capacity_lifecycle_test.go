package aws

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Attach a second managed-node storage fixture to the same team database. The
// native lease store reconciles each hold with the existing test backend. No
// physical guest is needed for the inventory persistence component.
func inventorySiblingLease(t *testing.T, f *inventoryFaultFixture, n int) EC2GuestLease {
	t.Helper()
	ctx := t.Context()
	db := f.store.Database()
	owner := f.lease.Owner
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT document FROM aws_cfn_stacks WHERE region=? AND id=?", owner.Region, owner.Deployment).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stack StackRecord
	if err := json.Unmarshal([]byte(raw), &stack); err != nil || len(stack.Resources) != 1 {
		t.Fatal("missing stack seed", err)
	}
	stack.Name = fmt.Sprintf("inventory-node-%d", n)
	stack.ID = fmt.Sprintf("%s-%d", owner.Deployment, n)
	owner.Deployment = stack.ID
	res := &stack.Resources[0]
	id, err := compileStackInstance(stack.ID, res.LogicalID, res.Properties, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	res.PhysicalID, owner.Instance = id, id
	leases := faultLeaseStore(t, db)
	lease, err := leases.Acquire(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	lease, err = leases.Reconcile(ctx, lease)
	if err != nil || lease.State != "held" {
		t.Fatal("new node lease was not held", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO aws_cfn_stacks(region,name,id,document) VALUES(?,?,?,?)", stack.Region, stack.Name, stack.ID, ssmEncode(stack)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)", stackResourceNamespace(stack.Region, res.Type), res.Type, id, stack.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO aws_ec2_instance_runtime VALUES(?,?,?,'{}','ready')", stack.Region, stack.ID, id); err != nil {
		t.Fatal(err)
	}
	return lease
}

func sizedInventoryItem(t *testing.T, name, marker string, size int) inventoryItem {
	t.Helper()
	item := *inventoryFaultWrite(name, "").Item
	item.Content = make([]map[string]string, 8)
	for i := range item.Content {
		item.Content[i] = map[string]string{"Name": "", "Version": "1"}
	}
	left := size - len(ssmEncode(item))
	for _, row := range item.Content {
		count := min(4096, left)
		if count < 0 {
			t.Fatal("requested inventory size is smaller than its envelope")
		}
		row["Name"] = strings.Repeat(marker, count)
		left -= count
	}
	if left != 0 || len(ssmEncode(item)) != size {
		t.Fatal("could not make the requested inventory size")
	}
	return item
}

func submitInventoryItem(t *testing.T, f *inventoryFaultFixture, lease EC2GuestLease, item inventoryItem, rejection string) {
	t.Helper()
	body := []byte(ssmEncode(map[string]any{"InstanceId": lease.Owner.Instance, "Items": []inventoryItem{item}}))
	if len(body) > inventoryRequestLimit {
		t.Fatal("fixture exceeded native request size")
	}
	in, err := decodeInventory("PutInventory", body)
	if err != nil {
		t.Fatal("request did not pass the native input validator", err)
	}
	out, err := f.api.inventory(t.Context(), inventoryNode{lease, "{}"}, "role-one", in)
	if rejection == "" {
		if err != nil || out == nil {
			t.Fatal("expected a committed inventory write", err)
		}
		return
	}
	var failure ssmFailure
	if out != nil || !errors.As(err, &failure) || failure.code != rejection {
		t.Fatalf("expected %s without acknowledgement, got %v", rejection, err)
	}
}

func TestSSMInventoryExactSnapshotAndEncodedByteLimits(t *testing.T) {
	own, peer := inventoryFaultSeed(t, "owner-budget"), inventoryFaultSeed(t, "peer-budget")
	peerBefore := inventoryFaultFrame(t, peer.api.db)
	nodes := []EC2GuestLease{own.lease}
	for i := 1; i < 16; i++ {
		nodes = append(nodes, inventorySiblingLease(t, own, i))
	}
	const perSnapshot = 32768
	for _, node := range nodes {
		for typ := range 16 {
			name := fmt.Sprintf("Custom:Quota%02d", typ)
			if typ == 0 {
				name = "Custom:Preserved" // Replaces the seed row on the original node.
			}
			submitInventoryItem(t, own, node, sizedInventoryItem(t, name, "a", perSnapshot), "")
		}
	}
	totals := func(wantCount, wantBytes int) {
		t.Helper()
		var count, used int
		err := own.api.db.QueryRow("SELECT count(*),sum(length(CAST(content AS BLOB))) FROM aws_ssm_inventory").Scan(&count, &used)
		if err != nil || count != wantCount || used != wantBytes {
			t.Fatalf("saved %d snapshots with %d encoded bytes, want %d / %d, err %v", count, used, wantCount, wantBytes, err)
		}
	}
	const ceiling = 8 << 20
	totals(256, ceiling)
	target := "Custom:Quota15"
	original := inventoryFaultRead(t, own, "role-one", inventoryRequest{TypeName: target, MaxResults: 1})
	if !reflect.DeepEqual(original["Entries"], sizedInventoryItem(t, target, "a", perSnapshot).Content[:1]) || original["NextToken"] == nil {
		t.Fatal("expected the original first entry and its continuation")
	}
	replacement := sizedInventoryItem(t, target, "b", perSnapshot)
	submitInventoryItem(t, own, nodes[0], replacement, "")
	totals(256, ceiling)
	got := inventoryFaultRead(t, own, "role-one", inventoryRequest{TypeName: target, MaxResults: 1})
	if !reflect.DeepEqual(got["Entries"], replacement.Content[:1]) || got["NextToken"] == nil || got["NextToken"] == original["NextToken"] {
		t.Fatal("same-size replacement did not publish the new entry and snapshot")
	}
	before := inventoryFaultFrame(t, own.api.db)
	submitInventoryItem(t, own, nodes[0], sizedInventoryItem(t, target, "b", perSnapshot+1), "TotalSizeLimitExceededException")
	if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
		t.Fatal("rejected oversized replacement changed saved inventory or owners")
	}
	submitInventoryItem(t, own, nodes[0], sizedInventoryItem(t, target, "b", perSnapshot-1024), "")
	totals(256, ceiling-1024)
	small := *inventoryFaultWrite("Custom:Replacement", "freed-slot").Item
	if len(ssmEncode(small)) >= 1024 {
		t.Fatal("expected enough byte capacity for the new row")
	}
	before = inventoryFaultFrame(t, own.api.db)
	submitInventoryItem(t, own, nodes[0], small, "TotalSizeLimitExceededException")
	if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
		t.Fatal("rejected 257th snapshot changed existing state")
	}
	clear := *inventoryFaultWrite(target, "").Item
	clear.Content = []map[string]string{}
	submitInventoryItem(t, own, nodes[0], clear, "")
	submitInventoryItem(t, own, nodes[0], small, "")
	own.reopen(t)
	totals(256, ceiling-perSnapshot+len(ssmEncode(small)))
	got = inventoryFaultRead(t, own, "role-one", inventoryRequest{TypeName: small.TypeName, MaxResults: 1})
	if !reflect.DeepEqual(got["Entries"], small.Content) || !reflect.DeepEqual(peerBefore, inventoryFaultFrame(t, peer.api.db)) {
		t.Fatal("reopen did not preserve the accepted replacement and independent peer")
	}
}

func TestSSMInventorySchemaLivesUntilLastNodeReleasesIt(t *testing.T) {
	own, peer := inventoryFaultSeed(t, "owner-schema"), inventoryFaultSeed(t, "peer-schema")
	peer.put(t, "Custom:Shared", "other-team")
	peerBefore := inventoryFaultFrame(t, peer.api.db)
	second := inventorySiblingLease(t, own, 2)
	firstItem := *inventoryFaultWrite("Custom:Shared", "first").Item
	secondItem := *inventoryFaultWrite("Custom:Shared", "second").Item
	submitInventoryItem(t, own, own.lease, firstItem, "")
	submitInventoryItem(t, own, second, secondItem, "")
	page := func(lease EC2GuestLease) map[string]any {
		t.Helper()
		got, err := own.api.inventory(t.Context(), inventoryNode{lease, "{}"}, "role-one", inventoryRequest{TypeName: firstItem.TypeName, MaxResults: 1})
		if err != nil {
			t.Fatal(err)
		}
		return got.(map[string]any)
	}
	beforeSecond := page(second)
	if !reflect.DeepEqual(beforeSecond["Entries"], secondItem.Content) {
		t.Fatal("sibling snapshot did not contain its own data")
	}
	clear := firstItem
	clear.Content = []map[string]string{}
	submitInventoryItem(t, own, own.lease, clear, "")
	mismatch := firstItem
	mismatch.Content = []map[string]string{{"name": "same letters with a different stored spelling", "Version": "1"}}
	before := inventoryFaultFrame(t, own.api.db)
	submitInventoryItem(t, own, own.lease, mismatch, "ItemContentMismatchException")
	if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
		t.Fatal("failed schema admission changed the sibling or its owner")
	}
	own.reopen(t)
	if !reflect.DeepEqual(page(second), beforeSecond) {
		t.Fatal("reopen lost the sibling snapshot")
	}
	// The real lease transition triggers retirement of only this node's data.
	leases := faultLeaseStore(t, own.api.db)
	if _, err := leases.Advance(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if out, err := own.api.inventory(t.Context(), inventoryNode{second, "{}"}, "role-one", inventoryRequest{TypeName: firstItem.TypeName, MaxResults: 1}); err == nil || out != nil {
		t.Fatal("stale lease retained inventory access")
	}
	submitInventoryItem(t, own, own.lease, mismatch, "")
	if !reflect.DeepEqual(page(own.lease)["Entries"], mismatch.Content) || !reflect.DeepEqual(peerBefore, inventoryFaultFrame(t, peer.api.db)) {
		t.Fatal("schema reclamation did not preserve the new owner snapshot and independent team")
	}
}
