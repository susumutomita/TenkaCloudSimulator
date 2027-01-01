//! Native CloudFormation Query API.
#[cfg(all(
    feature = "python",
    any(not(target_family = "wasm"), feature = "browser-stack")
))]
mod api;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub mod callback;
mod compile;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
mod custom;
pub(crate) mod custom_s3;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub mod driver;
#[cfg(feature = "stack-ecr")]
mod ecr;
mod ecs;
mod elb;
mod events;
mod iam;
mod iam_compile;
mod instance;
mod logs;
pub mod machines;
mod origin;
mod pattern;
#[cfg(feature = "stack-rds")]
mod rds;
pub(crate) mod records;
mod s3;
pub(crate) mod store;
pub(crate) mod vpc;
mod waf;
mod yaml;
use crate::sdk::Verified;
use http::{Request, Response};
use rusqlite::Connection;
use std::fmt::Write;
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
use tenka_sim_rules::{
    cfn::{
        Value, conditions, declarations, parameters,
        query::{self, Form, get},
    },
    policy,
};
#[derive(Debug)]
pub struct Error(pub(crate) &'static str, pub(crate) String);
pub(crate) type Result<T> = std::result::Result<T, Error>;
impl Error {
    pub(crate) fn validation(message: impl Into<String>) -> Self {
        Self("ValidationError", message.into())
    }
    fn denied(message: impl Into<String>) -> Self {
        Self("AccessDenied", message.into())
    }
}
impl From<query::Error> for Error {
    fn from(query::Error(code, message): query::Error) -> Self {
        Self(code, message)
    }
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
impl From<String> for Error {
    fn from(message: String) -> Self {
        Self::validation(message)
    }
}
/// The name of a resource whose template gives none: the stack, the logical ID
/// and a suffix that differs in every stack.
#[cfg(any(feature = "stack-ecr", feature = "stack-rds"))]
fn generated_name(record: &records::Record, key: &str) -> String {
    let unique = crate::sdk::digest_text(format!("{}\0{key}", record.id).as_bytes());
    let part = |text: &str| text.chars().take(24).collect::<String>();
    let mut name = format!("{}-{}-{}", part(&record.name), part(key), &unique[..12]);
    name.make_ascii_lowercase();
    while name.contains("--") {
        name = name.replace("--", "-");
    }
    name
}
fn from_json(v: &serde_json::Value) -> Value {
    use serde_json::Value as J;
    match v {
        J::Null => Value::Null,
        J::Bool(v) => Value::Bool(*v),
        J::String(v) => Value::String(v.clone()),
        J::Number(v) => Value::Number(v.to_string()),
        J::Array(a) => Value::Array(a.iter().map(from_json).collect()),
        J::Object(m) => Value::Object(m.iter().map(|(k, v)| (k.clone(), from_json(v))).collect()),
    }
}

type Input = Request<Vec<u8>>;
const NS: &str = "http://cloudformation.amazonaws.com/doc/2010-05-15/";

fn escape(s: &str) -> String {
    let clean: String = s
        .chars()
        .map(|c| match c {
            '\t' | '\n' | '\r' => c,
            '\0'..='\u{1f}' | '\u{fffe}' | '\u{ffff}' => '\u{fffd}',
            c => c,
        })
        .collect();
    crate::roles::xml::escape(&clean)
}

#[cfg(all(feature = "browser-stack", target_family = "wasm"))]
pub const RESOURCE_TYPES: [&str; 8] = [
    "AWS::SSM::Parameter",
    "AWS::IAM::Role",
    "AWS::Lambda::Function",
    "AWS::Lambda::Permission",
    "AWS::ApiGateway::RestApi",
    "AWS::ApiGateway::Method",
    "AWS::ApiGateway::Deployment",
    "AWS::ApiGateway::Stage",
];

fn check_template(t: &tenka_sim_rules::cfn::Object) -> Result<()> {
    declarations::check(t)?;
    #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
    if let Some(resources) = t.get("Resources").and_then(Value::object) {
        for resource in resources.values() {
            let kind = resource
                .object()
                .and_then(|v| v.get("Type"))
                .ok_or_else(internal)?
                .text();
            if !RESOURCE_TYPES.contains(&kind) {
                return Err(Error::validation(format!(
                    "Resource type not included in this build: {kind}"
                )));
            }
        }
    }
    Ok(())
}

/// Why the checks that ValidateTemplate and CreateStack share refuse a
/// template, for a service that hands templates over.
pub fn check_declarations(body: &str) -> std::result::Result<(), String> {
    validate(body).map(|_| ()).map_err(|error| error.1)
}

fn validate(body: &str) -> Result<String> {
    let t = yaml::parse(body).map_err(Error::validation)?;
    check_template(&t)?;
    let empty = Default::default();
    let defs = t
        .get("Parameters")
        .and_then(Value::object)
        .unwrap_or(&empty);
    let rules = t.get("Rules").and_then(Value::object).unwrap_or(&empty);
    let supplied = Default::default();
    parameters::check::<pattern::Regex>(defs, &supplied, false).map_err(Error::validation)?;
    conditions::check_rules(rules, defs, &supplied, false).map_err(Error::validation)?;
    let mut out = String::new();
    if let Some(Value::String(desc)) = t.get("Description") {
        write!(out, "<Description>{}</Description>", escape(desc)).unwrap();
    }
    out.push_str("<Parameters>");
    for (name, entry) in defs {
        let def = entry.object().unwrap_or(&empty);
        let secret = def.get("NoEcho") == Some(&Value::Bool(true));
        write!(
            out,
            "<member><ParameterKey>{}</ParameterKey><NoEcho>{secret}</NoEcho>",
            escape(name)
        )
        .unwrap();
        if let Some(Value::String(desc)) = def.get("Description") {
            write!(out, "<Description>{}</Description>", escape(desc)).unwrap();
        }
        if !secret && let Some(value) = def.get("Default").and_then(Value::scalar_text) {
            write!(out, "<DefaultValue>{}</DefaultValue>", escape(value)).unwrap();
        }
        out.push_str("</member>");
    }
    out.push_str("</Parameters>");
    let (cap, resources) =
        declarations::capability(t.get("Resources").and_then(Value::object).unwrap_or(&empty));
    if !resources.is_empty() {
        let reason = resources
            .into_iter()
            .map(String::as_str)
            .collect::<Vec<_>>()
            .join(", ");
        write!(out,"<Capabilities><member>{cap}</member></Capabilities><CapabilitiesReason>{}</CapabilitiesReason>",escape(&reason)).unwrap();
    }
    Ok(out)
}

fn internal() -> Error {
    Error(
        "InternalFailure",
        "Simulator stack operation failed.".into(),
    )
}
#[derive(Clone, Copy)]
pub struct StackChanged;

fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    participant: bool,
    machines: Option<&dyn machines::Machines>,
    r: &Input,
) -> Result<(String, bool)> {
    let header = |name: &str| {
        r.headers()
            .get(name)
            .map_or("", |h| h.to_str().unwrap_or("\u{fffd}"))
    };
    let region = query::region(
        r.uri().path() == "/" && r.uri().query().is_none_or(str::is_empty),
        header("x-simulator-region"),
        header("authorization"),
        !header("x-amz-security-token").is_empty(),
        r.body().len(),
    )?;
    if !crate::shared::query::valid_form(r.body()) {
        return Err(Error::validation("Invalid Query request."));
    }
    let mut form = Form::new();
    let mut repeated = false;
    for (key, value) in form_urlencoded::parse(r.body()).into_owned() {
        if let std::collections::btree_map::Entry::Vacant(slot) = form.entry(key) {
            slot.insert(value);
        } else {
            repeated = true
        }
    }
    let action = query::action(&form, repeated)?;
    let proof = r.extensions().get::<Verified>();
    if participant
        && proof.is_none()
        && matches!(
            action,
            "DescribeStacks" | "DescribeStackEvents" | "GetTemplate"
        )
    {
        return Err(Error::denied("Stack outputs are reserved for the host."));
    }
    let tx = db.transaction().map_err(|_| internal())?;
    let snapshot = if let Some(session) = proof.and_then(Verified::role) {
        session
            .snapshot(&tx)
            .filter(|_| session.name() == principal && session.expires() > host.unix_millis())
            .ok_or_else(|| Error::denied("Unknown exercise identity."))?
    } else {
        Identities::snapshot_in(&tx, principal).map_err(|_| internal())?
    };
    if !policy::is_administrator(principal) && snapshot.policy().is_none() {
        return Err(Error::denied("Unknown exercise identity."));
    }
    let authorize = |resource: &str| {
        let operation = format!("cloudformation:{action}");
        if snapshot.decision(&operation, resource) != Decision::Allowed {
            return Err(Error::denied(format!(
                "Identity policy does not allow {operation} on {resource}."
            )));
        }
        Ok(())
    };
    let name = get(&form, "StackName");
    let result = match action {
        "DescribeStacks" => records::describe(&tx, region, name, authorize)?,
        "GetTemplate" => {
            records::template(&tx, region, name, get(&form, "TemplateStage"), authorize)?
        }
        "DescribeStackEvents" => {
            events::describe(&tx, region, name, get(&form, "NextToken"), authorize)?
        }
        "CreateStack" => compile::create(&tx, host, machines, &snapshot, region, &form)?,
        "DeleteStack" => store::delete(&tx, host, &snapshot, region, &form)?,
        "ValidateTemplate" => {
            authorize("*")?;
            if form.contains_key("TemplateURL") {
                return Err(Error::validation(
                    "TemplateURL must be the TemplateUrl of an unexpired template of the local Serverless Application Repository. Send any other template as an inline TemplateBody.",
                ));
            }
            validate(get(&form, "TemplateBody"))?
        }
        _ => return Err(internal()),
    };
    tx.commit().map_err(|_| internal())?;
    Ok((
        format!(
            r#"<?xml version="1.0"?><{action}Response xmlns="{NS}"><{action}Result>{result}</{action}Result><ResponseMetadata><RequestId>local-simulator</RequestId></ResponseMetadata></{action}Response>"#
        ),
        matches!(action, "CreateStack" | "DeleteStack"),
    ))
}

fn error_text(code: &str, message: &str) -> String {
    format!(
        r#"<ErrorResponse xmlns="{NS}"><Error><Type>Sender</Type><Code>{code}</Code><Message>{}</Message></Error><RequestId>local-simulator</RequestId></ErrorResponse>"#,
        escape(message)
    )
}

/// A refusal in the error format of the Query APIs, before any service reads
/// the request.
pub fn refuse(code: &str, message: &str) -> Response<Vec<u8>> {
    Response::builder()
        .status(400)
        .header("content-type", "text/xml")
        .body(error_text(code, message).into_bytes())
        .unwrap()
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    participant: bool,
    machines: Option<&dyn machines::Machines>,
    r: &Input,
) -> Option<Response<Vec<u8>>> {
    if !query::matches(
        r.method().as_str(),
        r.headers()
            .get("content-type")
            .map_or(&[][..], |h| h.as_bytes()),
    ) {
        return None;
    }
    let mut response = Response::builder();
    let mut changed = false;
    let (status, body) = match dispatch(db, host, principal, participant, machines, r) {
        Ok((body, mutation)) => {
            changed = mutation;
            (200, body)
        }
        Err(Error(code, message)) => {
            // Go's http.MaxBytesReader closes the HTTP/1.1 connection only
            // when this route actually consumes more than the Query limit.
            if r.version() == http::Version::HTTP_11
                && r.body().len() > query::LIMIT
                && code == "ValidationError"
                && message == query::TOO_LARGE
            {
                response = response.header(http::header::CONNECTION, "close");
            }
            let status = match code {
                "AccessDenied" => 403,
                "NotImplemented" => 501,
                "InternalFailure" => 500,
                _ => 400,
            };
            (status, error_text(code, &message))
        }
    };
    let mut response = response
        .status(status)
        .header("content-type", "text/xml")
        .body(body.into_bytes())
        .unwrap();
    if changed {
        response.extensions_mut().insert(StackChanged);
    }
    Some(response)
}

/// Resolve the first enabled instance's start script without a simulator,
/// database, resource provisioning or execution.
pub fn stack_user_data(
    host: &dyn Host,
    name: &str,
    template: &str,
    parameters: &Form,
) -> std::result::Result<Vec<u8>, String> {
    if !query::valid_id(name, false) {
        return Err("Use a valid stack name.".into());
    }
    let mut record = records::Record {
        name: name.into(),
        region: "ap-northeast-1".into(),
        template: template.into(),
        parameters: parameters.clone(),
        ..Default::default()
    };
    compile::template(None, host, &mut record, "CAPABILITY_NAMED_IAM")
        .and_then(|()| instance::offline::script(&record))
        .map_err(|e| e.1)
}

#[cfg(test)]
mod tests {
    use super::*;
    const BASE: &str = "Resources:\n  Bucket:\n    Type: AWS::S3::Bucket\n";
    #[test]
    pub(crate) fn validation_preserves_inputs_and_omits_secret_defaults() {
        let body = format!(
            "{BASE}Parameters:\n  Hidden: {{Type: String, NoEcho: true, Default: secret}}\n  Visible: {{Type: String, Default: 0006}}"
        );
        let xml = validate(&body).unwrap();
        assert!(!xml.contains("secret"));
        assert!(xml.contains("<DefaultValue>0006</DefaultValue>"));
        assert!(xml.contains("<NoEcho>true</NoEcho>"));
        assert_eq!(
            validate(&format!("{BASE}{BASE}")).unwrap_err().1,
            "duplicate template key Resources"
        );
        assert!(validate(&format!("{BASE}---\n{{}}")).is_err());
    }
    #[test]
    fn tags_and_recursion_are_bounded() {
        let t = yaml::parse("x: !Join [':', [!Ref A, !Ref B]]").unwrap();
        assert!(t["x"].object().unwrap().contains_key("Fn::Join"));
        for extra in ["x: !Base64", "x: !If text", "x: !Sub [a, b]", "x: &x [*x]"] {
            assert!(yaml::parse(extra).is_err(), "{extra}");
        }
        assert!(yaml::parse(&format!("x: {}x{}", "[".repeat(34), "]".repeat(34))).is_err());
    }
}

/// The Go inventory includes resource handlers that may not be compiled in.
pub fn capabilities() -> serde_json::Value {
    let mut caps: serde_json::Value = serde_json::from_str(include_str!("capabilities.json"))
        .expect("CloudFormation capabilities");
    caps["resourceTypes"]
        .as_array_mut()
        .expect("resource type list")
        .retain(|kind| {
            let k = kind.as_str().expect("resource type");
            match k {
                k if k.starts_with("AWS::Lambda::") || k.starts_with("AWS::ApiGateway::") => {
                    cfg!(all(feature = "python", not(target_family = "wasm")))
                }
                "AWS::ECR::Repository" => cfg!(feature = "stack-ecr"),
                _ => declarations::supported(k),
            }
        });
    caps
}

#[test]
fn advertised_stack_resources_follow_the_runtime() {
    let caps = capabilities();
    let kinds = caps["resourceTypes"].as_array().unwrap();
    let python = cfg!(all(feature = "python", not(target_family = "wasm")));
    assert_eq!(caps["operations"].as_array().unwrap().len(), 6);
    assert!(kinds.iter().any(|v| v == "AWS::SSM::Parameter"));
    assert!(kinds.iter().any(|v| v == "AWS::CloudFront::VpcOrigin"));
    assert!(kinds.iter().any(|v| v == "AWS::ECS::TaskDefinition"));
    for k in [
        "AWS::Lambda::Function",
        "AWS::Lambda::Permission",
        "AWS::ApiGateway::Stage",
    ] {
        assert_eq!(kinds.iter().any(|v| v == k), python);
    }
    assert!(
        kinds
            .iter()
            .all(|v| declarations::supported(v.as_str().unwrap()))
    );
}
