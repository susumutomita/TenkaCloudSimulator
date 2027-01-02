//! What a task of a state machine asks of CodeBuild, and what it is told.
use serde_json::{Map, Value, json};
use std::fmt::Write;

pub const ACTIVITY: &str = "tenka-builds";
pub const FAILED: &str = "States.TaskFailed";
/// The characters that Step Functions accepts as a cause.
const CAUSE: usize = 32768;

/// What the token of a task receives.
#[derive(Debug, PartialEq)]
pub enum Answer {
    Success(String),
    Failure { code: String, cause: String },
}

impl Answer {
    pub fn failure(code: impl Into<String>, cause: impl Into<String>) -> Self {
        Self::Failure {
            code: code.into(),
            cause: cause.into(),
        }
    }

    pub fn denied(cause: impl Into<String>) -> Self {
        Self::failure("CodeBuild.AccessDeniedException", cause)
    }
}

/// The input of the activity that replaces a task which starts a build.
#[derive(Debug, Default, PartialEq)]
pub struct Order {
    pub execution: String,
    /// Whether the task waits for the end of the build.
    pub wait: bool,
    /// The parameters of StartBuild, named as CodeBuild names them.
    pub parameters: Map<String, Value>,
}

impl Order {
    pub fn read(text: &str) -> Result<Self, &'static str> {
        const NONE: &str = "the task has no parameters";
        let Ok(Value::Object(members)) = serde_json::from_str(text) else {
            return Err(NONE);
        };
        let (mut order, mut input) = (Self::default(), None);
        for (name, value) in members {
            match (&*name.to_ascii_lowercase(), value) {
                ("input", value) => input = Some(value),
                ("execution", Value::String(text)) => order.execution = text,
                ("wait", Value::Bool(wait)) => order.wait = wait,
                ("execution" | "wait", Value::Null) => {}
                ("execution" | "wait", _) => return Err(NONE),
                _ => {}
            }
        }
        match renamed(input.ok_or(NONE)?, false) {
            Value::Object(parameters) => order.parameters = parameters,
            _ => return Err("the task's parameters are not an object"),
        }
        Ok(order)
    }

    pub fn project(&self) -> &str {
        let name = self.parameters.get("projectName");
        name.and_then(Value::as_str).unwrap_or_default()
    }

    /// The parameters with the name of a project that the task gave as an ARN.
    pub fn input(mut self) -> Value {
        let name = self.project().rsplit('/').next().unwrap_or_default();
        let name = Value::String(name.to_owned());
        self.parameters.insert("projectName".into(), name);
        Value::Object(self.parameters)
    }
}

fn all(text: &str, allowed: &str) -> bool {
    text.bytes()
        .all(|b| b.is_ascii_alphanumeric() || allowed.as_bytes().contains(&b))
}

fn account(role: &str) -> Option<(&str, &str)> {
    let (account, name) = role.strip_prefix("arn:aws:iam::")?.split_once(":role/")?;
    (account.len() == 12 && account.bytes().all(|b| b.is_ascii_digit())).then_some((account, name))
}

pub fn is_role(arn: &str) -> bool {
    account(arn).is_some_and(|(_, name)| (1..=512).contains(&name.len()) && all(name, "_+=,.@/-"))
}

/// The ARN of a project that a task may name.
pub fn project(region: &str, role: &str, name: &str) -> Result<String, &'static str> {
    const WRONG: &str = "the task needs the name of a CodeBuild project in this account and Region";
    let (account, _) = account(role).ok_or(WRONG)?;
    let place = format!("arn:aws:codebuild:{region}:{account}:project/");
    let name = name.strip_prefix(&place).unwrap_or(name);
    let named = (2..=150).contains(&name.len())
        && name.as_bytes()[0].is_ascii_alphanumeric()
        && all(name, "_-");
    named.then(|| place + name).ok_or(WRONG)
}

/// Change the first letter of every field name. CodeBuild writes them in camel
/// case and Step Functions in Pascal case.
fn renamed(value: Value, upper: bool) -> Value {
    let rename = |name: &str| {
        let mut letters = name.chars();
        let Some(first) = letters.next() else {
            return String::new();
        };
        let changed: Vec<char> = match upper {
            true => first.to_uppercase().collect(),
            false => first.to_lowercase().collect(),
        };
        // One letter stays one letter.
        let first = match changed[..] {
            [one] => one,
            _ => first,
        };
        format!("{first}{}", letters.as_str())
    };
    match value {
        Value::Array(items) => items.into_iter().map(|item| renamed(item, upper)).collect(),
        Value::Object(members) => members
            .into_iter()
            .map(|(name, child)| (rename(&name), renamed(child, upper)))
            .collect::<Map<_, _>>()
            .into(),
        // Step Functions can write 5 as 5.0, which is no integer for CodeBuild.
        Value::Number(number) => match number.as_f64() {
            Some(whole) if number.is_f64() && whole.fract() == 0.0 && whole.abs() < 9e15 => {
                (whole as i64).into()
            }
            _ => number.into(),
        },
        other => other,
    }
}

fn milliseconds(value: &mut Value) {
    match value {
        Value::Array(items) => items.iter_mut().for_each(milliseconds),
        Value::Object(members) => {
            for (name, child) in members {
                match child.as_f64() {
                    Some(seconds) if name == "startTime" || name == "endTime" => {
                        *child = ((seconds * 1000.0).round() as i64).into();
                    }
                    _ => milliseconds(child),
                }
            }
        }
        _ => {}
    }
}

/// A build as Step Functions returns it: `{"Build":{…}}`, with the times in
/// milliseconds.
pub fn output(build: &Value) -> String {
    let mut build = build.clone();
    milliseconds(&mut build);
    let text = json!({"Build": renamed(build, true)}).to_string();
    // A cause shows this text as it is, so write it as Go does.
    let mut out = String::with_capacity(text.len());
    for letter in text.chars() {
        match letter {
            '<' | '>' | '&' | '\u{2028}' | '\u{2029}' => {
                let _ = write!(out, "\\u{:04x}", u32::from(letter));
            }
            _ => out.push(letter),
        }
    }
    out
}

/// The output of a build that did not succeed. A long one keeps only what
/// identifies the build and its end.
fn cause(build: &Value) -> String {
    let cause = output(build);
    if cause.chars().count() <= CAUSE {
        return cause;
    }
    output(&json!({
        "id": build["id"],
        "arn": build["arn"],
        "projectName": build["projectName"],
        "buildStatus": build["buildStatus"],
        "buildComplete": true,
    }))
}

/// The answer to a task that waits for a build, once the build has ended.
pub fn ended(build: &Value) -> Option<Answer> {
    if build["buildComplete"] != true {
        return None;
    }
    Some(match build["buildStatus"] == "SUCCEEDED" {
        true => Answer::Success(output(build)),
        false => Answer::failure(FAILED, cause(build)),
    })
}

/// The build in the answer of a CodeBuild operation, or how the task fails.
pub fn build(status: u16, body: &[u8]) -> Result<Value, Answer> {
    let mut answer: Value = serde_json::from_slice(body).unwrap_or_default();
    if status != 200 {
        let kind = answer["__type"].as_str().unwrap_or_default();
        let kind = match kind.rsplit('#').next() {
            None | Some("") => "CodeBuildException",
            Some(kind) => kind,
        };
        let message = answer["message"].as_str().unwrap_or_default();
        return Err(Answer::failure(format!("CodeBuild.{kind}"), message));
    }
    let build = match answer["builds"].as_array_mut().map(Vec::as_mut_slice) {
        Some([build]) => build.take(),
        _ => answer["build"].take(),
    };
    match build {
        Value::Object(_) => Ok(build),
        _ => Err(Answer::failure(
            FAILED,
            "TenkaCloud Simulator: the build is unknown",
        )),
    }
}
