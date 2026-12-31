use super::*;
use crate::shared::{
    audit::{NativeEvent, uuid},
    wire::encode,
};

pub(super) struct Event<'a> {
    pub request: &'a Request<Vec<u8>>,
    pub region: &'a str,
    pub principal: &'a str,
    pub input: &'a Input,
    pub known: bool,
    pub error: Option<&'a str>,
}
impl Event<'_> {
    pub fn record(&self, db: &mut Connection, host: &dyn Host) -> Option<String> {
        let request_id = uuid(host).ok()?;
        let mut fields = serde_json::Value::Null;
        let mut resources = "[]".to_owned();
        if self.known {
            fields["name"] = json!(self.input.name);
            resources = format!(
                r#"[{{"ResourceType":"AWS::SSM::Parameter","ResourceName":{}}}]"#,
                encode(&self.input.name)
            );
        }
        if rules::supported(&self.input.kind) {
            fields["type"] = json!(self.input.kind)
        }
        if self.input.overwrite {
            fields["overwrite"] = json!(true)
        }
        NativeEvent {
            request: self.request,
            region: self.region,
            principal: self.principal,
            error: self.error,
            source: "ssm.amazonaws.com",
            name: "PutParameter",
            fields,
            resources,
        }
        .record(db, host, &request_id);
        Some(request_id)
    }
}
