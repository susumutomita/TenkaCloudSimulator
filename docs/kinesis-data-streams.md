# Local Kinesis Data Streams

Use **AWS service catalog → Amazon Kinesis Data Streams → Streams** to create an unencrypted stream. Open its details to write a record with its partition key and base64 data. **Load shards** lists the current shards. Select one and use **Read from oldest** or **Read next records** to inspect its sequence numbers, keys and original bytes. The local API reference has individual **PutRecord**, **PutRecords**, **DescribeStream**, **ListShards**, **GetShardIterator** and **GetRecords** requests. Its example `example-stream` must exist before sending. Use the iterator returned by the service for **GetRecords**.

The stock SDK sends bytes directly. This example uses an already configured simulator client and a stream named `example-stream`.

```python
receipt = kinesis.put_record(StreamName="example-stream", PartitionKey="orders", Data=b"ordered\x00bytes")
position = kinesis.get_shard_iterator(
    StreamName="example-stream", ShardId=receipt["ShardId"],
    ShardIteratorType="AT_SEQUENCE_NUMBER", StartingSequenceNumber=receipt["SequenceNumber"],
)
page = kinesis.get_records(ShardIterator=position["ShardIterator"], Limit=1)
assert page["Records"][0]["Data"] == b"ordered\x00bytes"
```

Provisioned stream shards divide the entire 128-bit hash space. The local on-demand topology starts with four open shards. Placement is determined by the MD5 of the UTF-8 partition key or by the supplied decimal `ExplicitHashKey`. A new stream has its own identity even when it reuses a deleted stream's name and ARN. Stream mode changes keep its existing topology. Resharding, enhanced fan-out, closed-shard lineage and AWS throughput provisioning are outside the local workflow.

Record bytes, partition keys, decimal sequence numbers and approximate arrival times persist in the team's SQLite database. A successful single or batch entry has its own sequence. Batch results correspond to entries in request order. A full local record budget can reject individual batch entries. Retried writes can create additional records. `SequenceNumberForOrdering` must name a retained record with the same key and shard. A configured KMS identifier remains metadata. Record writes require `EncryptionType=NONE`.

`GetShardIterator` supports `TRIM_HORIZON`, `LATEST`, `AT_SEQUENCE_NUMBER`, `AFTER_SEQUENCE_NUMBER` and `AT_TIMESTAMP`. Sequence-based positions must refer to a retained record in the selected shard. A timestamp before or after the retained range starts at the oldest record or at the tip respectively. `GetRecords` returns rows in sequence order, an updated iterator and approximate arrival-time lag. A fresh read at the tip may return an empty page. Iterators and `ListShards` pagination last five minutes and survive restarting the same simulator database. Another team, Region or stream incarnation cannot use them. ListShards accepts the trim-horizon, latest and after-shard selectors for its fixed topology. Timestamp-based topology filters return a modeled validation error.

| Local limit | Value |
| --- | --- |
| Binary record plus UTF-8 partition key | 64 KiB |
| JSON request and PutRecords count | 256 KiB and 500 entries |
| Retained records and bytes per stream | 1,024 and 4 MiB |
| Retained records and bytes per team | 8,192 and 16 MiB |
| GetRecords page | Up to 100 records and 256 KiB of data and keys |
| Retention | 24 hours by default, 24–8,760 hours configurable |

Expiration uses the service clock. Reading or writing reclaims expired records. Shortening retention immediately removes old records and later increases cannot restore them. Deleting a stream removes its records and retires its continuations. Existing stream metadata from older databases determines the same initial shard layout on first read.

The official API documents the broader hosted service. [Kinesis Data Streams API Reference](https://docs.aws.amazon.com/kinesis/latest/APIReference/Welcome.html) · [Data retention](https://docs.aws.amazon.com/streams/latest/dev/kinesis-extended-retention.html) · [IAM actions and resources](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonkinesisdatastreams.html)
