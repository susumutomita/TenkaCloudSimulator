package aws

import (
	"reflect"
	"testing"
)

func TestSSMInventoryRetainsManagedRuntimePlan(t *testing.T) {
	own := inventoryFaultSeed(t, "managed-plan")
	before := inventoryFaultFrame(t, own.api.db)
	_, err := own.api.db.Exec(`CREATE TRIGGER inventory_replace_runtime_plan AFTER INSERT ON aws_ssm_inventory
		BEGIN UPDATE aws_ec2_instance_runtime SET plan='replacement' WHERE region=NEW.region AND instance=NEW.instance; END;`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := own.api.inventory(t.Context(), inventoryNode{own.lease, "{}"}, "role-one", inventoryFaultWrite("Custom:Target", "wrong-plan"))
	if err == nil || out != nil {
		t.Fatal("write succeeded after the retained guest plan changed", out, err)
	}
	if !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
		t.Fatal("the failed write changed the stored inventory or runtime plan")
	}
}
