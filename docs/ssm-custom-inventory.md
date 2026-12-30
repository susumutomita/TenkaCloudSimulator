# Systems Manager custom inventory

With the optional local EC2 runtime, an assumed role can submit customer-supplied inventory for a managed instance in its team's database. The instance must have a live provider receipt, a held guest lease, a ready runtime record and its original CloudFormation ownership. The service stores what the caller submits. It does not start a collector in the guest.

Use a native SSM client configured for the local simulator, the instance's region and temporary local role credentials. The role needs `ssm:PutInventory` to update entries and `ssm:ListInventoryEntries` to read them. Both use resource `*`. Policies using the array-valued `ssm:InventoryTypeName` condition exceed the local policy compiler's supported subset and are refused at policy submission.

```python
ssm.put_inventory(InstanceId=instance_id, Items=[{
    "TypeName": "Custom:Rack",
    "SchemaVersion": "1.0",
    "CaptureTime": "2026-01-15T12:00:00Z",
    "Content": [{"Rack": "North"}, {"Rack": "South"}],
}])
page = ssm.list_inventory_entries(
    InstanceId=instance_id, TypeName="Custom:Rack", MaxResults=1,
)
next_page = ssm.list_inventory_entries(
    InstanceId=instance_id, TypeName="Custom:Rack", MaxResults=1,
    NextToken=page["NextToken"],
)
```

`PutInventory` accepts one custom type per request. Its name begins with `Custom:` and an ASCII letter, followed by ASCII letters, digits or underscores. Submit schema version `1.0`, a UTC capture time to the second and an explicit array of entries. An attribute name begins with an ASCII letter and can contain up to 64 letters, digits or underscores. Values are strings of up to 4,096 Unicode characters. Each nonempty entry has at most 50 attributes. The union of their names and capitalization must match the existing live regional schema. Repeated entries keep their original order. Each request is limited to 64 KiB and 128 entries. The team may retain 256 node/type snapshots and 8 MiB of encoded content, with at most 20 live types in each region.

Submitting a new snapshot replaces all entries of that type on the addressed node. Sending the same capture time and content again preserves its continuation. Explicitly submitting `"Content": []` clears the rows for that node and type. A valid managed node with no such data returns an empty `Entries` array. Ending its lease retires its inventory in the same transaction. Successful native `DeleteStack` also removes every inventory type for the exact owned instance and lease fence in its final ownership-checked SQLite transaction. Physical sealing happens first: if the final deletion is refused or rolls back, the snapshots remain stored for reconciliation, while the sealed node stays ineligible. Cleanup rechecks absence after event/history writes and retires the associated VM lease only with a verified VM exit. Standalone lease journals are unchanged. A replacement instance cannot adopt the previous generation's data.

`ListInventoryEntries` accepts a page size of 1–50. Each continuation binds its team database, region, node generation, role incarnation, type, page size and saved snapshot. A change to that snapshot invalidates a prior continuation. Native requests for a missing or retired managed node fail. The database persists ordinary data across reopen, and every new request still requires its current live node.

For the Cloudscape inventory view, use the supported signed local console handoff endpoint to request `{"InventoryInstanceId":"i-…","Region":"…"}` in the same team. Redeem its one-use code through the normal console login form. The original role must retain read permission. Writes separately require current write permission. This handoff retains the exact node generation. The [embedded Scalar reference](/_simulator/docs/ssm-inventory.html) uses the same bound requests as the console.

The bounded implementation rejects system inventory types, content hashes, context fields and list filters. Aggregation, account-wide schema deletion, automatic collection, hybrid managed nodes and AWS retention schedules are outside this interface. The local limits above are separate from the service's documented quotas.

[PutInventory](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutInventory.html) · [ListInventoryEntries](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ListInventoryEntries.html) · [Custom inventory](https://docs.aws.amazon.com/systems-manager/latest/userguide/inventory-custom.html) · [SSM service authorization](https://docs.aws.amazon.com/service-authorization/latest/reference/list_ssm.html) · [Service quotas](https://docs.aws.amazon.com/general/latest/gr/ssm.html)
