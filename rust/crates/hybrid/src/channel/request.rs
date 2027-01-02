//! A custom resource request of CloudFormation and its answer.
use crate::{
    failure::public,
    provision::{Fault, new_fault},
};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, value::RawValue};
use std::{fmt, time::Duration};
use time::OffsetDateTime;

/// CloudFormation's limits for an answer and for a physical ID.
pub const ANSWER: usize = 4096;
pub const PHYSICAL: usize = 1024;
pub const REASON: usize = 1024;
/// The name of the work of the channel in the text of a failure.
pub const ANSWERS: &str = "CustomResource";

pub type Attributes = Map<String, Value>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Change {
    Create,
    Update,
    Delete,
}

#[derive(Clone, Debug)]
pub struct CustomRequest {
    /// None for a type of request that nobody knows.
    pub change: Option<Change>,
    /// The ResponseURL.
    pub answer_to: String,
    pub stack: String,
    pub id: String,
    pub kind: String,
    pub logical: String,
    /// It is empty for a creation.
    pub physical: String,
    /// The ResourceProperties and the OldResourceProperties as they came. The last one
    /// is empty if the request has none.
    pub properties: String,
    pub old: String,
    /// When CloudFormation sent it.
    pub sent: OffsetDateTime,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
struct Message<'a> {
    request_type: String,
    #[serde(rename = "ResponseURL")]
    response_url: String,
    stack_id: String,
    request_id: String,
    resource_type: String,
    logical_resource_id: String,
    physical_resource_id: String,
    #[serde(borrow)]
    resource_properties: Option<&'a RawValue>,
    #[serde(borrow)]
    old_resource_properties: Option<&'a RawValue>,
}

impl CustomRequest {
    /// Nothing for a message that is no request.
    pub fn parse(message: &[u8], sent: OffsetDateTime) -> Option<Self> {
        let message: Message<'_> = serde_json::from_slice(message).ok()?;
        let text = |raw: Option<&RawValue>| raw.map_or_else(String::new, |raw| raw.get().into());
        Some(Self {
            change: match message.request_type.as_str() {
                "Create" => Some(Change::Create),
                "Update" => Some(Change::Update),
                "Delete" => Some(Change::Delete),
                _ => None,
            },
            answer_to: message.response_url,
            stack: message.stack_id,
            id: message.request_id,
            kind: message.resource_type,
            logical: message.logical_resource_id,
            physical: message.physical_resource_id,
            properties: text(message.resource_properties),
            old: text(message.old_resource_properties),
            sent,
        })
    }

    pub fn creates(&self) -> bool {
        self.change == Some(Change::Create)
    }

    pub fn updates(&self) -> bool {
        self.change == Some(Change::Update)
    }

    pub fn deletes(&self) -> bool {
        self.change == Some(Change::Delete)
    }

    /// The account of the stack.
    pub fn account(&self) -> &str {
        self.stack.split(':').nth(4).unwrap_or_default()
    }

    /// When the stack stops waiting for the answer.
    pub fn expiry(&self) -> OffsetDateTime {
        self.sent + self.timeout()
    }

    /// The ServiceTimeout of the template, or CloudFormation's default. The stack
    /// goes on without the resource after that time.
    pub fn timeout(&self) -> Duration {
        let properties: Value = serde_json::from_str(&self.properties).unwrap_or_default();
        let stated = match &properties["ServiceTimeout"] {
            Value::String(text) => text.parse().ok(),
            // Go prints the whole number 300.0 as 300.
            Value::Number(number) => number
                .as_f64()
                .filter(|seconds| seconds.fract() == 0.0 && (1.0..=3600.0).contains(seconds))
                .map(|seconds| seconds as u64),
            _ => None,
        };
        Duration::from_secs(stated.filter(|s| (1..=3600).contains(s)).unwrap_or(3600))
    }

    /// The answer for a resource. One without a physical ID gets its logical ID.
    pub fn success(&self, physical: &str, data: Attributes) -> CustomResponse {
        let physical = match physical {
            "" => &self.logical,
            physical => physical,
        };
        CustomResponse {
            status: "SUCCESS",
            physical_resource_id: physical.into(),
            stack_id: self.stack.clone(),
            request_id: self.id.clone(),
            logical_resource_id: self.logical.clone(),
            reason: String::new(),
            data,
        }
    }
}

#[derive(Clone, Debug, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct CustomResponse {
    status: &'static str,
    pub physical_resource_id: String,
    stack_id: String,
    request_id: String,
    logical_resource_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    reason: String,
    #[serde(skip_serializing_if = "Map::is_empty")]
    data: Attributes,
}

/// A request that gets no answer: its IDs leave no room for one, or its stack
/// stopped waiting while another copy was at work.
#[derive(Debug)]
pub struct NoAnswer;

impl fmt::Display for NoAnswer {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("the request gets no answer")
    }
}

impl std::error::Error for NoAnswer {}

impl CustomResponse {
    pub fn encode(&self) -> Vec<u8> {
        serde_json::to_vec(self).expect("an answer has only text keys")
    }

    /// An answer that CloudFormation accepts.
    pub fn fit(&self) -> Result<Vec<u8>, Fault> {
        let body = self.encode();
        if body.len() > ANSWER {
            return Err(new_fault(
                ANSWERS,
                "Data",
                "the result is longer than the 4096 bytes that CloudFormation accepts",
            ));
        }
        Ok(body)
    }

    /// The answer for a failure. It shows only a public text. Any other error can
    /// hold a value of the request or a text of another service. The reason gets the
    /// room that the IDs leave.
    pub fn refuse(mut self, error: &anyhow::Error) -> Result<Vec<u8>, NoAnswer> {
        let fault = public(error).unwrap_or_else(|| new_fault(ANSWERS, "", "an unexpected error"));
        let mut reason = fault.to_string();
        self.status = "FAILED";
        self.data = Map::new();
        let mut limit = REASON;
        while limit > 0 {
            if reason.len() > limit {
                let end = (0..=limit).rev().find(|at| reason.is_char_boundary(*at));
                reason.truncate(end.unwrap_or_default());
            }
            self.reason = format!("TenkaCloud Simulator: {reason}");
            let body = self.encode();
            if body.len() <= ANSWER {
                return Ok(body);
            }
            limit /= 2;
        }
        Err(NoAnswer)
    }
}
