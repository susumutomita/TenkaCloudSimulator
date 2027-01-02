//! The events of builds in the CloudWatch Logs of the emulator. Every field comes
//! from the admitted build. Nothing changes the build if an event cannot be written.
use super::Delegated;
use crate::clock;
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::{sync::Arc, time::Duration};
use tenka_sim_aws_catalog::value::Failure;
use tenka_sim_catalog_compute::codebuild::ports::{Caller, Emit, LogEvent, Logs};

const WAIT: Duration = Duration::from_secs(2);
const LARGEST: usize = 8192;

/// One event of the life of a build.
struct Event {
    region: String,
    group: String,
    stream: String,
    status: String,
    create_group: bool,
}

impl Delegated {
    fn deliver(&self, event: &Event) {
        let ctx = self.ctx(WAIT);
        let send = |operation: &str, input: &Value| {
            let target = format!("Logs_20140328.{operation}");
            let body = input.to_string().into_bytes();
            let Ok((answer, status)) = self.json(&ctx, &event.region, "logs", &target, body) else {
                return false;
            };
            if answer.len() > LARGEST || status == 200 {
                return answer.len() <= LARGEST;
            }
            let failure: Value = serde_json::from_slice(&answer).unwrap_or_default();
            let kind = failure["__type"].as_str().unwrap_or_default();
            operation == "CreateLogGroup"
                && status == 400
                && matches!(
                    kind,
                    "ResourceAlreadyExistsException"
                        | "com.amazonaws.logs#ResourceAlreadyExistsException"
                )
        };
        let mut request = json!({"logGroupName": event.group, "logStreamName": event.stream});
        if event.status == "IN_PROGRESS" {
            let group = json!({"logGroupName": event.group});
            if event.create_group && !send("CreateLogGroup", &group) {
                return;
            }
            if !send("CreateLogStream", &request) {
                return;
            }
        }
        request["logEvents"] = json!([{
            "timestamp": clock::now().unix_timestamp_nanos() / 1_000_000,
            "message": format!("Build {}", event.status),
        }]);
        send("PutLogEvents", &request);
    }
}

/// The ports of CodeBuild take it as a shared value, and an event outlives the call.
pub struct Writer(pub Arc<Delegated>);

impl Logs for Writer {
    fn prepare(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        event: LogEvent<'_>,
    ) -> Result<Option<Emit>, Failure> {
        let region = caller.region;
        if !(self.0.natives.operator)(caller.extensions, region) {
            return Ok(None);
        }
        let Some(allows) = caller.policy(tx, event.role)? else {
            return Ok(None);
        };
        let group = format!(
            "arn:aws:logs:{region}:{}:log-group:{}",
            tenka_sim_rules::aws::ACCOUNT,
            event.group
        );
        let stream = format!("{group}:log-stream:{}", event.stream);
        if !allows("logs:PutLogEvents", &stream)
            || event.status == "IN_PROGRESS" && !allows("logs:CreateLogStream", &stream)
        {
            return Ok(None);
        }
        let event = Event {
            region: region.into(),
            group: event.group.into(),
            stream: event.stream.into(),
            status: event.status.into(),
            create_group: allows("logs:CreateLogGroup", &group),
        };
        let delegated = self.0.clone();
        Ok(Some(Box::new(move |_| delegated.deliver(&event))))
    }
}
