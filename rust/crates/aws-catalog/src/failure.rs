//! Map typed catalog failures to the selected operation's exception shape.
//! Query XML uses that shape to translate the final wire code. Extra modeled
//! fields and operation-specific structured errors belong to the responder.
mod family;
#[cfg(test)]
mod tests;

use crate::{Route, Service, raw::Fault};

/// Use an empty operation for Query requests whose action is not known yet.
/// A preferred exception normally has to be declared by this operation.
pub fn mapped(
    service: &Service,
    operation: &str,
    fault: &Fault,
    preferred: Option<&str>,
) -> (String, u16, String) {
    let preferred = preferred.filter(|s| !s.is_empty());
    let (code, status) = Mapping { service, operation }.resolve(&fault.kind, preferred);
    (code.to_owned(), status, fault.message.clone())
}

struct Mapping<'a> {
    service: &'a Service,
    operation: &'a str,
}

impl<'a> Mapping<'a> {
    fn model(&self) -> &str {
        &self.service.definition().model
    }
    fn lists(&self, code: &str) -> bool {
        self.service
            .model()
            .operations
            .get(self.operation)
            .is_some_and(|op| op.errors.iter().any(|e| e == code))
    }
    fn live_analytics(&self) -> bool {
        self.model() == "timestream-query"
            || self.model() == "timestream-write"
                && matches!(self.operation, "WriteRecords" | "DescribeEndpoints")
    }

    fn resolve(&self, kind: &str, preferred: Option<&'a str>) -> (&'a str, u16) {
        if self.service.model().metadata.protocol == "ec2" {
            return family::ec2(kind, preferred);
        }
        if kind == "missing"
            && let Some(code) = preferred
        {
            return (code, 400);
        }
        if kind == "unimplemented" {
            return ("UnknownOperationException", 501);
        }
        let (mut code, mut status) = self.error_code(kind);
        if kind == "denied" {
            (code, status) = self.denial(code, status);
        }
        let mut preferred = preferred;
        match (self.model(), kind) {
            ("license-manager", "internal") => (code, status) = ("ServerInternalException", 500),
            ("budgets", "internal") if self.lists("InternalErrorException") => {
                (code, status) = ("InternalErrorException", 500)
            }
            ("mediapackage" | "mediapackage-vod", "limit") if preferred.is_none() => {
                preferred = Some("TooManyRequestsException")
            }
            _ => {}
        }
        if let Some(name) = preferred
            && self.lists(name)
        {
            code = name;
            status = self.status(name, kind);
        }
        if self.live_analytics()
            && (code != "InternalServerException"
                || self.model() == "timestream-query" && self.operation == "Query")
        {
            status = 400;
        }
        (code, status)
    }

    fn error_code(&self, kind: &str) -> (&'a str, u16) {
        let model = self.service.model();
        if let Some(op) = model.operations.get(self.operation) {
            let errors: Vec<_> = if self.model() == "securityagent" && op.errors.is_empty() {
                vec![
                    "ValidationException",
                    "InternalServerException",
                    "ResourceNotFoundException",
                    "ConflictException",
                    "AccessDeniedException",
                    "ServiceQuotaExceededException",
                ]
            } else {
                op.errors.iter().map(String::as_str).collect()
            };
            if let Some((name, family)) = family::select(&errors, kind) {
                return (name, self.status(name, family));
            }
        }
        if model.metadata.protocol == "query" {
            return family::query(kind);
        }
        let kind = if self.model() == "connecthealth" && kind == "tags" {
            "validation"
        } else {
            kind
        };
        let (code, _) = family::default(kind);
        (code, self.status(code, kind))
    }

    fn denial(&self, code: &'a str, status: u16) -> (&'a str, u16) {
        const DENIED: &str = "AccessDeniedException";
        match self.model() {
            "cloud9" if self.operation.contains("Membership") => ("ForbiddenException", 400),
            "mgh" => (DENIED, 400),
            "discovery" => ("AuthorizationErrorException", 400),
            "cloudhsmv2" => ("CloudHsmAccessDeniedException", 400),
            "kinesis" if matches!(self.service.route(self.operation), Route::Declared { spec, .. } if spec["Kind"] == "native") => {
                (DENIED, 400)
            }
            "swf" => {
                let code = "OperationNotPermittedFault";
                (code, self.http_status(code).unwrap_or(400))
            }
            "transfer" if self.lists(DENIED) => (DENIED, 400),
            "resource-groups"
            | "kafka"
            | "mq"
            | "chime-sdk-meetings"
            | "chime-sdk-messaging"
            | "medialive"
            | "mediapackage"
            | "mediapackage-vod"
            | "mediaconnect"
            | "pinpoint"
                if self.lists("ForbiddenException") =>
            {
                ("ForbiddenException", 403)
            }
            "ecs" | "healthlake" | "ds" if code == DENIED && self.lists(DENIED) => (code, 400),
            _ if self.live_analytics() => (code, 400),
            _ => (code, status),
        }
    }

    fn http_status(&self, code: &str) -> Option<u16> {
        let error = self.service.model().shapes.get(code)?.error.as_ref()?;
        u16::try_from(error["httpStatusCode"].as_u64()?)
            .ok()
            .filter(|n| *n != 0)
    }

    fn status(&self, code: &str, kind: &str) -> u16 {
        let client = !matches!(kind, "denied" | "internal");
        match (self.model(), code) {
            ("firehose", "ServiceUnavailableException") => return 500,
            ("backup", _) if client => return 400,
            ("workspaces-instances", "ValidationException") => return 400,
            ("workspaces-instances", "AccessDeniedException") => return 403,
            ("workspaces-instances", "ResourceNotFoundException") => return 404,
            ("workspaces-instances", "ConflictException") => return 409,
            ("workspaces-instances", "ServiceQuotaExceededException") => return 402,
            ("workspaces-instances", "ThrottlingException") => return 429,
            ("workspaces-instances", "InternalServerException") => return 500,
            (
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
                | "ssm-contacts",
                "AccessDeniedException",
            ) => return 400,
            ("compute-optimizer", "OptInRequiredException") => return 403,
            ("cloudcontrol", "ConcurrentModificationException") => return 500,
            _ => {}
        }
        if let Some(status) = self.http_status(code) {
            return status;
        }
        if client && self.service.model().metadata.protocol == "json" {
            return 400;
        }
        family::default(kind).1
    }
}
