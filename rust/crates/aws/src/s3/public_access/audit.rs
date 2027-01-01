//! A native event starts after shared S3 preflight and before IAM evaluation.
//! The response and event share an ID even for a rejected operation.
use super::{Failure, Input, ROOT, Settings, internal, rules};
use crate::parameters::{audit::NativeEvent, wire::encode};
use percent_encoding::percent_decode_str;
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::Host;

pub(in crate::buckets) struct Audit {
    action: &'static str,
    region: String,
    fields: Value,
    resources: String,
}

impl Audit {
    pub(in crate::buckets) fn begin(
        db: &Connection,
        name: &str,
        request: &Input,
        params: &[(String, String)],
    ) -> Option<Self> {
        let path = percent_decode_str(request.uri().path()).decode_utf8_lossy();
        let suffix = path.strip_prefix('/')?.strip_prefix(name)?;
        let action = rules::audit_action(
            name,
            request.method().as_str(),
            params,
            matches!(suffix, "" | "/"),
        )?;
        let region = db.query_row("SELECT region FROM buckets WHERE name=?", [name], |r| {
            r.get::<_, String>(0)
        });
        let (region, fields, resources) = match region {
            Ok(region) => (
                region,
                json!({"bucketName":name}),
                format!(
                    r#"[{{"ResourceType":"AWS::S3::Bucket","ResourceName":{}}}]"#,
                    encode(&name)
                ),
            ),
            Err(_) => {
                let field = |name| {
                    std::str::from_utf8(super::super::value(request.headers(), name))
                        .unwrap_or_default()
                };
                let scope = field("authorization")
                    .split_once("Credential=")
                    .map(|(_, rest)| rest);
                (
                    rules::region(field("x-simulator-region"), scope).into(),
                    Value::Null,
                    "[]".into(),
                )
            }
        };
        Some(Self {
            action,
            region,
            fields,
            resources,
        })
    }

    pub(super) fn note(&mut self, settings: &Settings) -> Result<(), Failure> {
        self.fields[ROOT] = serde_json::to_value(settings).map_err(|_| internal())?;
        Ok(())
    }

    pub(in crate::buckets) fn finish(
        self,
        db: &mut Connection,
        host: &dyn Host,
        request: &Input,
        principal: &str,
        id: &str,
        error: Option<&Failure>,
    ) {
        if !rules::record(error) {
            return;
        }
        NativeEvent {
            request,
            region: &self.region,
            principal,
            error: error.map(|e| e.code),
            source: "s3.amazonaws.com",
            name: self.action,
            fields: self.fields,
            resources: self.resources,
        }
        .record(db, host, id)
    }
}
