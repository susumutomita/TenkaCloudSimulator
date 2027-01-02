use super::*;
use crate::raw::Fault;

fn body(model: &str, code: &str, kind: &str, preferred: Option<&str>, message: &str) -> String {
    let service = crate::load(model).unwrap();
    let failure = Failure {
        fields: Default::default(),
        fault: Fault {
            kind: kind.into(),
            message: message.into(),
        },
        code: preferred.map(str::to_owned),
    };
    let response = error(&service, "", code, 400, message, "request", &failure);
    assert_eq!(response.status(), 400);
    assert_eq!(response.headers()["x-amzn-errortype"], code);
    String::from_utf8(response.into_body()).unwrap()
}

#[test]
fn encoder_only_for_special_responses() {
    assert_eq!(
        body("pcs", "ValidationException", "validation", None, "bad &"),
        r#"{"__type":"ValidationException","message":"bad \u0026","reason":"other"}
"#
    );
    assert_eq!(
        body(
            "pcs",
            "ServiceQuotaExceededException",
            "limit",
            None,
            "full"
        ),
        r#"{"__type":"ServiceQuotaExceededException","message":"full","serviceCode":"pcs"}
"#
    );
    assert_eq!(
        body("dsql", "ValidationException", "validation", None, "bad"),
        r#"{"message":"bad","reason":"other"}
"#
    );
    assert_eq!(
        body("pcs", "ConflictException", "conflict", None, "busy"),
        r#"{"__type":"ConflictException","message":"busy"}"#
    );
    assert_eq!(
        body(
            "dsql",
            "ValidationException",
            "missing",
            Some("ValidationException"),
            "missing"
        ),
        r#"{"message":"missing"}"#
    );
}

#[test]
fn shared_and_explicit_validation() {
    for (model, key, shared, explicit) in [
        ("evs", "reason", "fieldValidationFailed", "other"),
        ("odb", "reason", "fieldValidationFailed", "other"),
        ("repostspace", "reason", "fieldValidationFailed", "other"),
        ("vpc-lattice", "reason", "fieldValidationFailed", "other"),
        ("security-ir", "reason", "FIELD_VALIDATION_FAILED", "OTHER"),
        (
            "qbusiness",
            "reason",
            "FIELD_VALIDATION_FAILED",
            "FIELD_VALIDATION_FAILED",
        ),
        (
            "deadline",
            "reason",
            "FIELD_VALIDATION_FAILED",
            "FIELD_VALIDATION_FAILED",
        ),
        (
            "workspaces-instances",
            "Reason",
            "FIELD_VALIDATION_FAILED",
            "FIELD_VALIDATION_FAILED",
        ),
        (
            "bedrock-agentcore",
            "reason",
            "FieldValidationFailed",
            "FieldValidationFailed",
        ),
        (
            "nova-act",
            "reason",
            "FieldValidationFailed",
            "FieldValidationFailed",
        ),
    ] {
        for (preferred, expected) in [(None, shared), (Some("ValidationException"), explicit)] {
            let raw = body(model, "ValidationException", "validation", preferred, "bad");
            let obj: serde_json::Value = serde_json::from_str(&raw).unwrap();
            assert_eq!(obj[key], expected, "{model} {preferred:?}");
            assert!(!raw.ends_with('\n'));
        }
    }
}

#[test]
fn modeled_details() {
    for (model, code, kind, expected) in [
        (
            "ebs",
            "AccessDeniedException",
            "denied",
            r#"{"Message":"m","Reason":"UNAUTHORIZED_ACCOUNT"}"#,
        ),
        (
            "rbin",
            "ValidationException",
            "token",
            r#"{"Message":"m","Reason":"INVALID_PAGE_TOKEN"}"#,
        ),
        (
            "efs",
            "BadRequest",
            "validation",
            r#"{"ErrorCode":"BadRequest","Message":"m"}"#,
        ),
        (
            "deadline",
            "ServiceQuotaExceededException",
            "limit",
            r#"{"message":"m","reason":"SERVICE_QUOTA_EXCEEDED_EXCEPTION","serviceCode":"deadline"}"#,
        ),
        (
            "nova-act",
            "ServiceQuotaExceededException",
            "limit",
            r#"{"message":"m","quotaCode":"simulator-limit","serviceCode":"nova-act"}"#,
        ),
        (
            "vpc-lattice",
            "ServiceQuotaExceededException",
            "limit",
            r#"{"message":"m","serviceCode":"vpc-lattice"}"#,
        ),
        (
            "qbusiness",
            "ConflictException",
            "conflict",
            r#"{"message":"m"}"#,
        ),
    ] {
        assert_eq!(body(model, code, kind, None, "m"), expected, "{model}");
    }
}

#[test]
fn arc_uses_first_recognized_reason() {
    let arc = |message: &str| {
        body(
            "arc-zonal-shift",
            "ValidationException",
            "validation",
            None,
            message,
        )
    };
    assert_eq!(
        arc("Missing required member awayFrom"),
        r#"{"message":"Missing required member awayFrom","reason":"MissingValue"}"#
    );
    assert_eq!(
        arc("bad nextToken"),
        r#"{"message":"bad nextToken","reason":"InvalidToken"}"#
    );
    assert_eq!(arc("bad"), r#"{"message":"bad"}"#);
}

#[test]
fn security_ir_case_error_details() {
    let service = crate::load("security-ir").unwrap();
    for (kind, code, status) in [
        ("conflict", "ConflictException", 409),
        ("limit", "ServiceQuotaExceededException", 402),
    ] {
        let mut f = crate::attach::fault(kind, code, "case operation failed");
        for (k, v) in [
            ("resourceId", "case-123"),
            ("resourceType", "case"),
            ("serviceCode", "security-ir"),
        ] {
            f.fields.insert(k.into(), Raw::String(v.into()));
        }
        let reply = error(
            &service,
            "",
            code,
            status,
            "case operation failed",
            "request",
            &f,
        );
        let body: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
        assert_eq!(body["resourceId"], "case-123");
        assert_eq!(body["resourceType"], "case");
        if kind == "limit" {
            assert_eq!(body["serviceCode"], "security-ir");
        }
    }
}
