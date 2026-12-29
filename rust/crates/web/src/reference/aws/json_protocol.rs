use super::{Catalog, text};
use serde_json::{Value, json};
use std::collections::BTreeMap;

impl Catalog {
    pub(super) fn denial(&self, op: &Value, official: &Value) -> (String, u16) {
        let name = text(&op["Name"]);
        let service = text(&self.spec["Model"]);
        let errors: Vec<_> = official["errors"]
            .as_array()
            .into_iter()
            .flatten()
            .map(text)
            .collect();
        let candidates = ["AccessDeniedException", "ForbiddenError"];
        let code = candidates.into_iter().find(|s| errors.contains(s));
        let status = code
            .and_then(|c| self.model["shapes"][c]["error"]["httpStatusCode"].as_u64())
            .unwrap_or(403) as u16;
        let (code, status) = match service {
            "cloud9" if name.contains("Membership") => ("ForbiddenException", 400),
            "discovery" => ("AuthorizationErrorException", 400),
            "cloudhsmv2" => ("CloudHsmAccessDeniedException", 400),
            "swf" => ("OperationNotPermittedFault", 400),
            "kinesis" if op["Kind"] == "native" => ("AccessDeniedException", 400),
            "timestream-query" => (code.unwrap_or("AccessDeniedException"), 400),
            "timestream-write" if matches!(name, "WriteRecords" | "DescribeEndpoints") => {
                (code.unwrap_or("AccessDeniedException"), 400)
            }
            "mgh" => ("AccessDeniedException", 400),
            "ecs" | "healthlake" | "ds" | "transfer" if code == Some("AccessDeniedException") => {
                ("AccessDeniedException", 400)
            }
            "service-quotas"
            | "organizations"
            | "lightsail"
            | "payment-cryptography"
            | "license-manager"
            | "route53-recovery-cluster"
            | "pinpoint-sms-voice-v2"
            | "globalaccelerator"
            | "odb"
            | "workspaces"
            | "kendra"
            | "frauddetector"
            | "keyspaces"
            | "iotfleetwise"
            | "sso-admin"
            | "rekognition"
            | "ssm-contacts"
                if code != Some("ForbiddenError") =>
            {
                ("AccessDeniedException", 400)
            }
            _ => (code.unwrap_or("AccessDeniedException"), status),
        };
        (code.into(), status)
    }

    pub(super) fn json_paths(&mut self, ops: &[Value]) -> Value {
        let mut targets = vec![];
        let mut examples = json!({});
        let mut denials: BTreeMap<u16, (Vec<String>, Vec<&str>)> = BTreeMap::new();
        for op in ops {
            let name = text(&op["Name"]);
            let target = format!("{}.{name}", text(&self.model["metadata"]["targetPrefix"]));
            examples[name] = json!({"summary":format!("X-Amz-Target: {target}"),"value":op.get("Fixed").cloned().unwrap_or_else(||json!({}))});
            targets.push(target);
            let official = &self.model["operations"][name];
            let (code, status) = self.denial(op, official);
            let (codes, names) = denials.entry(status).or_default();
            if !codes.contains(&code) {
                codes.push(code)
            }
            names.push(name);
            for direction in ["input", "output"] {
                let shape = &self.model["operations"][name][direction];
                if let Some(n) = shape.as_str().filter(|n| !n.is_empty()) {
                    let n = n.to_owned();
                    self.schema(&n);
                }
            }
        }
        let service = text(&self.spec["Model"]);
        let title = text(&self.spec["Title"]);
        let version = text(&self.model["metadata"]["jsonVersion"]);
        let media = format!("application/x-amz-json-{version}");
        let mut responses = json!({
           "200":{"description":"Projected official output shape.","content":{(media.clone()):{"schema":{"type":"object"}}}},
           "400":{"description":"Modeled exception in __type."},
           "501":{"description":"Official operation not implemented by the simulator."}
        });
        for (status, (codes, names)) in &denials {
            let mut message = format!(
                "{} from local identity policy evaluation",
                codes.join(" or ")
            );
            if denials.len() > 1 {
                message.push_str(" for ");
                message.push_str(&names.join(", "));
            }
            if *status != 403 {
                message = format!("Modeled exception in __type, including {message}");
            }
            responses[status.to_string()] = json!({"description":format!("{message}.")});
        }
        for &(model, status, description) in super::DESCRIPTIONS {
            if model == service {
                responses[status] = json!({"description":description});
            }
        }
        if service == "workspaces-instances" {
            for (status, name) in [
                ("404", "ResourceNotFoundException"),
                ("409", "ConflictException"),
                ("402", "ServiceQuotaExceededException"),
            ] {
                responses[status] = json!({"description":format!("{name} in __type, with the status the API reference gives it.")});
            }
        }
        let mut header = json!({"name":"X-Amz-Target","in":"header","required":true,"schema":{"type":"string","enum":targets}});
        if service == "servicediscovery" {
            let initial = format!(
                "{}.ListNamespaces",
                text(&self.model["metadata"]["targetPrefix"])
            );
            header["example"] = json!(initial);
            header["schema"]["default"] = json!(initial);
            for (name, body) in [
                (
                    "GetOperation",
                    json!({"OperationId":"REPLACE_WITH_OPERATION_ID"}),
                ),
                ("GetService", json!({"Id":"REPLACE_WITH_SERVICE_ID"})),
                (
                    "CreateService",
                    json!({"Name":"web","NamespaceId":"REPLACE_WITH_NAMESPACE_ID","Type":"HTTP"}),
                ),
                (
                    "RegisterInstance",
                    json!({"ServiceId":"REPLACE_WITH_SERVICE_ID","InstanceId":"web-1","Attributes":{"color":"blue"}}),
                ),
                (
                    "DiscoverInstances",
                    json!({"NamespaceName":"apps","ServiceName":"web","HealthStatus":"ALL"}),
                ),
                (
                    "DeregisterInstance",
                    json!({"ServiceId":"REPLACE_WITH_SERVICE_ID","InstanceId":"web-1"}),
                ),
            ] {
                examples[name]["value"] = body;
            }
        }
        if service == "cloud9" {
            for name in [
                "CreateEnvironmentMembership",
                "DescribeEnvironmentMemberships",
                "UpdateEnvironmentMembership",
                "DeleteEnvironmentMembership",
            ] {
                let mut body = json!({"environmentId":"REPLACE_WITH_ENVIRONMENT_ID"});
                if !name.starts_with("Describe") {
                    body["userArn"] = json!("arn:aws:sts::000000000000:assumed-role/ROLE/SESSION");
                }
                if name.starts_with("Create") || name.starts_with("Update") {
                    body["permissions"] = json!("read-only");
                }
                examples[name]["value"] = body;
            }
        }
        let mut paths = json!({"/":{"post":{
          "operationId":format!("{service}JSONOperation"),"tags":[title],"summary":format!("{title} JSON {version} operations"),
          "description":"Choose the X-Amz-Target of one implemented operation. Request and response members follow the linked official input/output schemas.",
          "parameters":[header],"requestBody":{"required":true,"content":{(media.as_str()):{"schema":{"type":"object"},"examples":examples}}},"responses":responses
        }}});
        self.extend_json(&mut paths, ops, &media);
        paths
    }
}
