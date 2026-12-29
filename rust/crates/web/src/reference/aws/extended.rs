//! Service-specific examples and native operation links for Scalar. Fragments
//! select a documented operation while keeping the HTTP endpoint at POST /.
use super::{Catalog, Value, json, text};

impl Catalog {
    pub(super) fn extend_json(&mut self, paths: &mut Value, ops: &[Value], media: &str) {
        let service = text(&self.spec["Model"]);
        if service == "application-autoscaling" {
            let post = &mut paths["/"]["post"];
            let examples = &mut post["requestBody"]["content"][media]["examples"];
            for op in ops {
                let name = text(&op["Name"]);
                examples[name]["value"] = scaling_example(name);
            }
            post["responses"]["400"] = json!({"description":"Modeled validation, missing resource, conflicting ownership or local capacity limit."});
            post["responses"]["500"] =
                json!({"description":"The target transaction or local storage failed."});
            return;
        }
        let (success, modeled) = match service {
            "kinesis" => (
                "Actual response from the local stream.",
                "Modeled Kinesis exception",
            ),
            "timestream-write" | "timestream-query" => (
                "The native response from this local table.",
                "A modeled LiveAnalytics error",
            ),
            _ => return,
        };
        let service = service.to_owned();
        for op in ops {
            let name = text(&op["Name"]);
            let Some((description, example)) = native_example(&service, name) else {
                continue;
            };
            let official = &self.model["operations"][name];
            let (code, status) = self.denial(op, official);
            let input = text(&official["input"]).to_owned();
            let output = text(&official["output"]).to_owned();
            let target = format!("{}.{name}", text(&self.model["metadata"]["targetPrefix"]));
            let mut responses = json!({
                "200":{"description":success,"content":{(media):{"schema":self.schema(&output)}}},
                "400":{"description":format!("{modeled}.")}
            });
            responses[status.to_string()] = json!({"description":format!("{modeled}, including {code} from local identity policy evaluation.")});
            let request = self.schema(&input);
            paths[format!("/#{name}")] = json!({"post":{
                "operationId":format!("{service}{name}"),"summary":name,"tags":[self.spec["Title"]],"description":description,
                "parameters":[{"name":"X-Amz-Target","in":"header","required":true,"example":target,
                    "schema":{"type":"string","enum":[target],"default":target}}],
                "requestBody":{"required":true,"content":{(media):{"schema":request,"example":example}}},
                "responses":responses
            }});
        }
    }
}

fn native_example(service: &str, name: &str) -> Option<(&'static str, Value)> {
    let details = match (service, name) {
        ("timestream-query", "Query") => (
            "Replace measurements.metrics with an existing table or edit the bounded SELECT.",
            json!({"QueryString":"SELECT time, measure_name, measure_value::double FROM measurements.metrics ORDER BY time DESC"}),
        ),
        ("timestream-write", "WriteRecords") => (
            "Choose a local table and replace Time with current Unix milliseconds in its memory-store retention window.",
            json!({"DatabaseName":"measurements","TableName":"metrics","Records":[{
                "MeasureName":"temperature","MeasureValue":"21.5","MeasureValueType":"DOUBLE",
                "Time":"replace-with-current-unix-milliseconds","TimeUnit":"MILLISECONDS"
            }]}),
        ),
        ("kinesis", _) => (
            "Send this native operation to a local stream. Replace example-stream with an existing stream. GetRecords uses the current iterator from GetShardIterator or NextShardIterator.",
            kinesis_example(name)?,
        ),
        _ => return None,
    };
    Some(details)
}

fn kinesis_example(name: &str) -> Option<Value> {
    let mut body = json!({"StreamName":"example-stream"});
    match name {
        "DescribeStream" | "ListShards" => {}
        "PutRecord" => {
            body["PartitionKey"] = json!("example");
            body["Data"] = json!("c2NhbGFy");
        }
        "PutRecords" => body["Records"] = json!([{"PartitionKey":"example","Data":"c2NhbGFy"}]),
        "GetShardIterator" => {
            body["ShardId"] = json!("shardId-000000000000");
            body["ShardIteratorType"] = json!("TRIM_HORIZON");
        }
        "GetRecords" => body = json!({"ShardIterator":"paste-a-current-shard-iterator","Limit":25}),
        _ => return None,
    }
    Some(body)
}

// Keep the same local target, policy and schedule throughout the lifecycle.
fn scaling_example(name: &str) -> Value {
    const TABLE: &str = "example-orders";
    const POLICY: &str = "read-utilization";
    const SCHEDULE: &str = "scheduled-reads";
    let mut body = json!({"ServiceNamespace":"dynamodb","ScalableDimension":"dynamodb:table:ReadCapacityUnits","ResourceId":format!("table/{TABLE}")});
    match name {
        "RegisterScalableTarget" => {
            body["MinCapacity"] = json!(2);
            body["MaxCapacity"] = json!(8);
        }
        "DescribeScalableTargets" => return json!({"ServiceNamespace":"dynamodb"}),
        "PutScalingPolicy" => {
            body["PolicyName"] = json!(POLICY);
            body["PolicyType"] = json!("TargetTrackingScaling");
            body["TargetTrackingScalingPolicyConfiguration"] = json!({
                "TargetValue":60,
                "CustomizedMetricSpecification":{
                    "Namespace":"Training/Capacity","MetricName":"ReadUtilization","Statistic":"Average","Unit":"Percent",
                    "Dimensions":[{"Name":"TableName","Value":TABLE}]
                }
            });
        }
        "DeleteScalingPolicy" => body["PolicyName"] = json!(POLICY),
        "PutScheduledAction" => {
            body["ScheduledActionName"] = json!(SCHEDULE);
            body["Schedule"] = json!("at(2099-01-01T00:00:00)");
            body["ScalableTargetAction"] = json!({"MinCapacity":4,"MaxCapacity":8});
        }
        "DeleteScheduledAction" => body["ScheduledActionName"] = json!(SCHEDULE),
        _ => {}
    }
    body
}
