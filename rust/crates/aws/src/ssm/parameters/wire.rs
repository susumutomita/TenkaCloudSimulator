use super::*;
use crate::shared::wire::{Fields, encode, normalize};
use serde::Deserialize;
use serde_json::value::RawValue;
use std::collections::BTreeMap;

#[derive(Default)]
pub(super) struct Input {
    pub name: String,
    pub names: Vec<String>,
    pub value: String,
    pub kind: String,
    pub description: Option<String>,
    pub overwrite: bool,
    pub with_decryption: bool,
    pub key_id: Option<String>,
    pub tier: String,
    pub data_type: String,
    pub path: String,
    pub recursive: bool,
    pub max_results: i64,
    pub next_token: String,
}

fn decode<'a, T: Deserialize<'a>>(raw: &'a RawValue) -> Result<T> {
    serde_json::from_str(raw.get()).map_err(|_| Failure::invalid("Invalid request field type."))
}
impl Input {
    pub fn parse(op: Operation, data: &[u8]) -> Result<Self> {
        if data.len() > 48 << 10 {
            return Err(Failure::invalid(
                "Parameter requests are limited to 48 KiB.",
            ));
        }
        let data = normalize(data);
        let Fields(fields) = serde_json::from_slice(&data)
            .map_err(|_| Failure::invalid("Expected one JSON request object."))?;
        // Go validates presence on a map, then type-checks each occurrence.
        let last: BTreeMap<_, _> = fields.iter().map(|(k, v)| (k.as_str(), v.get())).collect();
        for (field, value) in last {
            if value == "null" {
                return Err(Failure::invalid("Request fields cannot be null."));
            }
            if !op.fields().contains(&field) {
                return Err(Failure::invalid(format!(
                    "Unsupported request field: {field}"
                )));
            }
        }
        let count = fields.len();
        let mut input = Self::default();
        for (field, v) in fields {
            if v.get() == "null" {
                continue;
            }
            match field.as_str() {
                "Name" => input.name = decode::<String>(v)?.trim().into(),
                "Names" => {
                    input.names = decode::<Vec<Option<String>>>(v)?
                        .into_iter()
                        .map(Option::unwrap_or_default)
                        .collect()
                }
                "Value" => input.value = decode(v)?,
                "Type" => input.kind = decode(v)?,
                "Description" => input.description = Some(decode(v)?),
                "KeyId" => input.key_id = Some(decode(v)?),
                "Overwrite" => input.overwrite = decode(v)?,
                "WithDecryption" => input.with_decryption = decode(v)?,
                "Tier" => input.tier = decode(v)?,
                "DataType" => input.data_type = decode(v)?,
                "Path" => input.path = decode(v)?,
                "Recursive" => input.recursive = decode(v)?,
                "MaxResults" => input.max_results = decode(v)?,
                "NextToken" => input.next_token = decode(v)?,
                _ => return Err(Failure::internal()),
            }
        }
        if op == Operation::Batch {
            input.names = rules::delete_names(input.names, count)?
        }
        Ok(input)
    }
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Parameter {
    pub name: String,
    #[serde(rename = "Type")]
    pub kind: String,
    pub value: String,
    pub version: i64,
    pub last_modified_date: serde_json::Number,
    #[serde(rename = "ARN")]
    pub arn: String,
    pub data_type: &'static str,
    #[serde(skip)]
    pub description: String,
}
impl Parameter {
    pub fn metadata(self) -> serde_json::Value {
        let mut item = json!({"Name":self.name,"Type":self.kind,"Description":self.description,"Version":self.version,"LastModifiedDate":self.last_modified_date,"DataType":"text","Tier":"Standard"});
        if self.kind == "SecureString" {
            item["KeyId"] = json!(rules::ALIAS)
        }
        item
    }
}
#[derive(Serialize)]
#[serde(untagged, rename_all_fields = "PascalCase")]
pub(super) enum Output {
    Put {
        tier: &'static str,
        version: i64,
    },
    Get {
        parameter: Parameter,
    },
    Many {
        invalid_parameters: Vec<String>,
        parameters: Vec<Parameter>,
    },
    Delete {},
    Batch {
        deleted_parameters: Vec<String>,
        invalid_parameters: Vec<String>,
    },
    Page {
        #[serde(skip_serializing_if = "String::is_empty")]
        next_token: String,
        parameters: Vec<Parameter>,
    },
    Describe {
        #[serde(skip_serializing_if = "String::is_empty")]
        next_token: String,
        parameters: Vec<serde_json::Value>,
    },
}
pub(crate) fn error(failure: Failure) -> Response<Vec<u8>> {
    response(Err(failure), None, None)
}

pub(super) fn response(
    output: Result<Output>,
    decision: Option<Decision>,
    request_id: Option<String>,
) -> Response<Vec<u8>> {
    let (status, mut body) = match output {
        Ok(value) => (200, encode(&value)),
        Err(e) => (
            match e.code {
                "AccessDeniedException" => 403,
                "UnknownOperationException" => 501,
                "InternalServerError" => 500,
                _ => 400,
            },
            encode(&json!({"__type":e.code,"message":e.message})),
        ),
    };
    body.push('\n');
    let mut builder = Response::builder()
        .status(status)
        .header("Content-Type", "application/x-amz-json-1.1");
    if let Some(d) = decision {
        builder = builder.header("X-Simulator-IAM-Decision", d.as_str())
    }
    if let Some(id) = request_id {
        builder = builder.header("X-Amzn-RequestId", id)
    }
    builder.body(body.into_bytes()).expect("fixed SSM headers")
}
