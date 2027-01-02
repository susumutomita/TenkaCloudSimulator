//! One read of the emulator as its operator, and the parts of its answers.
use crate::{
    clock::Ctx,
    emulator::{Call, Emulator, OBJECT_LIMIT},
    form::Form,
    stacks::{at, text_at, xml},
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use http::Method;
use roxmltree::Node;
use serde_json::Value;
use std::fmt;

/// An error that the emulator reported for one call.
#[derive(Debug)]
pub struct Refusal {
    pub operation: &'static str,
    pub code: String,
}

impl fmt::Display for Refusal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "the AWS Emulator refused {}: {}",
            self.operation, self.code
        )
    }
}

impl std::error::Error for Refusal {}

pub fn refused_with(error: &anyhow::Error, code: &str) -> bool {
    error
        .downcast_ref::<Refusal>()
        .is_some_and(|refusal| refusal.code == code)
}

pub fn no_list() -> anyhow::Error {
    anyhow!("the AWS Emulator answered without a list")
}

pub fn other_resource() -> anyhow::Error {
    anyhow!("the AWS Emulator did not describe the resources that it listed")
}

pub struct Source<'a> {
    pub emulator: &'a Emulator,
    pub ctx: &'a Ctx,
    /// The Region of the signature.
    pub region: &'a str,
}

fn json_code(data: &[u8]) -> Option<String> {
    let failure: Value = serde_json::from_slice(data).ok()?;
    let kind = text(&failure, "__type").ok()?;
    Some(kind.rsplit('#').next().unwrap_or_default().to_owned())
}

fn xml_code(data: &[u8]) -> Option<String> {
    xml(data, |root| {
        text_at(root, "Error>Code") + &text_at(root, "Code")
    })
    .ok()
}

impl Source<'_> {
    fn send(
        &self,
        operation: &'static str,
        call: Call<'_>,
        code: fn(&[u8]) -> Option<String>,
    ) -> Result<Vec<u8>> {
        let signer = self.emulator.operator();
        let reply = self.emulator.call_as(self.ctx, signer, call)?;
        ensure!(
            reply.body().len() <= OBJECT_LIMIT,
            "the AWS Emulator gave an incomplete answer"
        );
        if reply.status() == 200 {
            return Ok(reply.into_body());
        }
        // Without a code, the operation says enough.
        let mut code = code(reply.body()).unwrap_or_default();
        if code.is_empty()
            && let Some(kind) = reply.headers().get("x-amzn-errortype")
            && let Ok(kind) = kind.to_str()
        {
            code = kind.split(':').next().unwrap_or_default().into();
        }
        Err(Refusal { operation, code }.into())
    }

    /// An operation of an AWS JSON service.
    pub fn json(&self, service: &str, operation: &'static str, input: &Value) -> Result<Value> {
        let (prefix, version) = match service {
            "codebuild" => ("CodeBuild_20161006", "1.1"),
            "cognito-idp" => ("AWSCognitoIdentityProviderService", "1.1"),
            "dynamodb" => ("DynamoDB_20120810", "1.0"),
            "logs" => ("Logs_20140328", "1.1"),
            "states" => ("AWSStepFunctions", "1.0"),
            _ => bail!("no JSON service"),
        };
        let call = Call::new(self.region, service, Method::POST, "/")
            .header("content-type", &format!("application/x-amz-json-{version}"))
            .header("x-amz-target", &format!("{prefix}.{operation}"))
            .body(input.to_string());
        let data = self.send(operation, call, json_code)?;
        Ok(serde_json::from_slice(&data)?)
    }

    /// An operation of an AWS Query service. The function gets the root of the answer.
    pub fn query<T>(
        &self,
        service: &str,
        operation: &'static str,
        parameters: &[(&str, &str)],
        read: impl FnOnce(Node<'_, '_>) -> Result<T>,
    ) -> Result<T> {
        let version = match service {
            "iam" => "2010-05-08",
            _ => "2010-05-15",
        };
        let named = [("Action", operation), ("Version", version)];
        let form = Form::of(named.into_iter().chain(parameters.iter().copied()));
        let call = Call::new(self.region, service, Method::POST, "/")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(form.encode());
        xml(&self.send(operation, call, xml_code)?, read)?
    }

    /// A read of a REST service.
    fn rest(
        &self,
        service: &str,
        operation: &'static str,
        path: &str,
        parameters: &[(&str, &str)],
        code: fn(&[u8]) -> Option<String>,
    ) -> Result<Vec<u8>> {
        let query = Form::of(parameters.iter().copied());
        let call = Call::new(self.region, service, Method::GET, path).query(query);
        self.send(operation, call, code)
    }

    pub fn rest_json(
        &self,
        service: &str,
        operation: &'static str,
        path: &str,
        parameters: &[(&str, &str)],
    ) -> Result<Value> {
        // Lambda names its error in a header.
        let none = |_: &[u8]| None;
        let data = self.rest(service, operation, path, parameters, none)?;
        Ok(serde_json::from_slice(&data)?)
    }

    pub fn rest_xml<T>(
        &self,
        service: &str,
        operation: &'static str,
        path: &str,
        parameters: &[(&str, &str)],
        read: impl FnOnce(Node<'_, '_>) -> Result<T>,
    ) -> Result<T> {
        let data = self.rest(service, operation, path, parameters, xml_code)?;
        xml(&data, read)?
    }
}

/// The rows of a list in XML. A row with an unknown name or a text makes the whole
/// answer unusable, because nobody could say what the list leaves out.
pub fn rows<'a, 'd>(root: Node<'a, 'd>, path: &str, name: &str) -> Result<Vec<Node<'a, 'd>>> {
    let list = at(root, path).pop().ok_or_else(no_list)?;
    let strange = |node: Node<'_, '_>| {
        node.is_element() && node.tag_name().name() != name
            || node.is_text() && !node.text().unwrap_or_default().trim().is_empty()
    };
    ensure!(!list.children().any(strange), no_list());
    Ok(list.children().filter(Node::is_element).collect())
}

/// A member of a JSON object. Its name can have another case, and null is none.
pub fn member<'a>(value: &'a Value, name: &str) -> Option<&'a Value> {
    let members = value.as_object()?.iter();
    let named = members.filter(|(known, _)| known.eq_ignore_ascii_case(name));
    named
        .map(|(_, value)| value)
        .rfind(|value| !value.is_null())
}

pub fn text(value: &Value, name: &str) -> Result<String> {
    match member(value, name) {
        None => Ok(String::new()),
        Some(text) => Ok(text.as_str().context("a member is no text")?.into()),
    }
}

/// A whole number, or null. Zero is a value of its own.
pub fn count(value: &Value, name: &str) -> Result<Value> {
    match member(value, name) {
        None => Ok(Value::Null),
        Some(number) => Ok(number.as_i64().context("a member is no number")?.into()),
    }
}

pub fn number(value: &Value, name: &str) -> Result<f64> {
    member(value, name).map_or(Ok(0.0), |number| {
        number.as_f64().context("a member is no number")
    })
}

pub fn list<'a>(value: &'a Value, name: &str) -> Result<&'a [Value]> {
    let list = member(value, name).ok_or_else(no_list)?;
    Ok(list.as_array().context("a member is no list")?)
}

#[test]
fn a_list_has_only_rows_and_a_member_any_case() {
    let count = |text: &str| {
        xml(text.as_bytes(), |root| {
            rows(root, "Result>Roles", "member").map(|rows| rows.len())
        })
        .unwrap()
        .ok()
    };
    let list = |inside: &str| format!("<A><Result><Roles>{inside}</Roles></Result></A>");
    assert_eq!(count(&list("\n<member/> <member/>")), Some(2));
    assert_eq!(count(&list("")), Some(0));
    assert_eq!(count(&list("<member/><other/>")), None);
    assert_eq!(count(&list("<member/>text")), None);
    assert_eq!(count("<A><Result/></A>"), None);
    let value = serde_json::json!({"Name": "a", "size": 1.5, "empty": null});
    assert_eq!(text(&value, "name").unwrap(), "a");
    assert_eq!(text(&value, "empty").unwrap(), "");
    assert!(text(&value, "size").is_err() && self::count(&value, "size").is_err());
    assert_eq!(json_code(br#"{"__type":"a#Missing"}"#).unwrap(), "Missing");
}
