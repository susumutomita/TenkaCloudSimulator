# Amazon Timestream for LiveAnalytics

Create a database and table with the ordinary `timestream-write` client. The same team can write timestamped measurements and read them with `timestream-query`. Both JSON 1.0 clients sign with `timestream` and send the prefix `Timestream_20181101`. Supply the simulator's loopback endpoint to both clients. `DescribeEndpoints` returns the actual numeric loopback listener used by the request and a one-minute cache period.

```python
import time

write.create_database(DatabaseName="measurements")
write.create_table(DatabaseName="measurements", TableName="metrics")
write.write_records(
    DatabaseName="measurements",
    TableName="metrics",
    Records=[{
        "Dimensions": [{"Name": "rack", "Value": "west"}],
        "MeasureName": "temperature",
        "MeasureValueType": "DOUBLE",
        "MeasureValue": "21.5",
        "Time": str(time.time_ns()),
        "TimeUnit": "NANOSECONDS",
    }],
)
page = query.query(QueryString=(
    'SELECT time, rack, measure_name, measure_value::double '
    'FROM "measurements"."metrics" ORDER BY time DESC LIMIT 1'
))
assert page["Rows"][0]["Data"][-1]["ScalarValue"] == "21.5"
write.delete_table(DatabaseName="measurements", TableName="metrics")
write.delete_database(DatabaseName="measurements")
```

In the Cloudscape catalog, open **Amazon Timestream for LiveAnalytics**, select the database and open the table details. **Write record** uses the current time. **Query records** reads the table through the query API and displays its column types through the selected measure type. The two Scalar references have dedicated **WriteRecords** and **Query** operations. Set the example table name and supply a current measurement time when writing. Resource creation, persistence, permission checks and cleanup use the same APIs across all three clients.

## Records and retention

A batch contains 1–100 single-measure records. Supported scalar types are DOUBLE, BIGINT, BOOLEAN and VARCHAR. Time units are seconds, milliseconds, microseconds and nanoseconds. The simulator combines CommonAttributes and record attributes, rejects overlapping dimension names and stores the measurement at nanosecond precision. The table, dimension set, timestamp and measure name form the identity. Version defaults to 1. An update requires a higher Version and a compatible type. The native response reports MemoryStore and Total counts. A mixed batch returns RejectedRecordsException with the original indices and applicable existing versions after its accepted rows commit.

The memory retention clock follows the actual table configuration, with a six-hour default. Shrinking the window removes expired records. Extending the window preserves records that remain live. The simulator rejects measurements older than the memory window or more than 15 minutes in the future. Local budgets are 128 retained measurements per table and 1,024 per team. Dimension limits are 128 names per record, 60 name bytes and 256 value bytes. The local record-size check counts the supplied measure name, scalar and dimension bytes and eight timestamp bytes against 2 KiB. Magnetic storage, multi-measure records, external KMS encryption and delivery to rejected-data buckets are unavailable.

## Query results and permissions

The supported SELECT names time, measure_name, a typed measure_value or individual dimensions from one local database.table. Double-quoted database, table and dimension names are supported. A measure_name equality clause, ORDER BY time with optional ASC/DESC, and an integer LIMIT are optional. Values with a different stored measure type and missing dimensions return NullValue. Query rejects joins, aggregates, wildcard projection, Query Insights and queries without a table. Local queries allow 16 columns, 4,096 query bytes and 256 KiB per complete result.

MaxRows is 1–1,000. A result page contains the stored columns and values, the QueryId and an opaque NextToken when rows remain. The result snapshot is tied to the authorized principal, region, table creation and exact statement. A token can be used five times within one hour. Advancing to a later token retires earlier ones. Retrying the same ClientToken and parameters within five minutes returns the same snapshot. After the retry window it is refused until four hours have passed. Team storage holds up to 64 outstanding query snapshots. Deleting the table also removes its samples and snapshots.

Use `timestream:WriteRecords` and `timestream:Select` on the specific table ARN. Endpoint discovery uses `timestream:DescribeEndpoints` on `*`. Query page reads recheck the current grant. Each team has its own process, SQLite database and credentials. The local engine simulates LiveAnalytics. Amazon Timestream for InfluxDB uses separate APIs and a different database product. AWS's published change to new-customer LiveAnalytics availability is independent of local execution. [AWS availability](https://docs.aws.amazon.com/timestream/latest/developerguide/AmazonTimestreamForLiveAnalytics-availability-change.html) · [WriteRecords](https://docs.aws.amazon.com/timestream/latest/APIReference/API_WriteRecords.html) · [Query](https://docs.aws.amazon.com/timestream/latest/APIReference/API_query_Query.html) · [IAM](https://docs.aws.amazon.com/service-authorization/latest/reference/list_timestream.html)
