package catalog

// Fragment labels select an operation in the reference; browsers POST to the
// ordinary JSON endpoint with its native X-Amz-Target, exactly as the SDK does.
func (b *binding) kinesisReference(paths map[string]map[string]any, schemas map[string]any, media, tag string) {
	stream := map[string]any{"StreamName": "example-stream"}
	examples := map[string]map[string]any{
		"DescribeStream": stream, "ListShards": stream,
		"PutRecord":        {"StreamName": "example-stream", "PartitionKey": "example", "Data": "c2NhbGFy"},
		"PutRecords":       {"StreamName": "example-stream", "Records": []any{map[string]any{"PartitionKey": "example", "Data": "c2NhbGFy"}}},
		"GetShardIterator": {"StreamName": "example-stream", "ShardId": "shardId-000000000000", "ShardIteratorType": "TRIM_HORIZON"},
		"GetRecords":       {"ShardIterator": "paste-a-current-shard-iterator", "Limit": 25},
	}
	for name, example := range examples {
		op := b.model.Operations[name]
		target := b.model.Metadata.TargetPrefix + "." + name
		paths["/#"+name] = map[string]any{"post": map[string]any{"operationId": "kinesis" + name, "summary": name, "tags": []any{tag}, "description": "Send this native operation to a local stream. Replace example-stream with an existing stream. GetRecords uses the current iterator from GetShardIterator or NextShardIterator.",
			"parameters":  []any{map[string]any{"name": "X-Amz-Target", "in": "header", "required": true, "example": target, "schema": map[string]any{"type": "string", "enum": []any{target}, "default": target}}},
			"requestBody": map[string]any{"required": true, "content": map[string]any{media: map[string]any{"schema": b.schema(op.Input, schemas, 0), "example": example}}},
			"responses":   b.denialResponses(name, "Modeled Kinesis exception", map[string]any{"200": map[string]any{"description": "Actual response from the local stream.", "content": map[string]any{media: map[string]any{"schema": b.schema(op.Output, schemas, 0)}}}, "400": map[string]any{"description": "Modeled Kinesis exception."}}),
		}}
	}
}
