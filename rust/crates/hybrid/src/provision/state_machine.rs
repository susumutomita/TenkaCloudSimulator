//! Definitions of state machines that the emulator cannot run.
//!
//! The AWS Emulator runs a state machine but cannot start a CodeBuild build from one.
//! Tenka runs the builds, so a task that starts one becomes an activity, the kind of
//! task that a worker outside of Step Functions performs.
use super::{
    adapt::printed,
    constant::constant,
    error::{Error, Result, refuse},
    json::{self, Html, Json},
    template::Template,
    types::{ROLE, STATE_MACHINE},
    value::{Fields, FieldsMut, Pattern, is, is_null, items, object, pattern, words},
};
use std::sync::LazyLock;
use tenka_sim_rules::cfn::{Object, Value};

const BUILD_TASK: &str = ":states:::codebuild:startBuild";
const BUILD_AND_WAIT: &str = ":states:::codebuild:startBuild.sync";

/// The number of seconds without a sign of Tenka after which a task fails.
pub const BUILD_HEARTBEAT: u32 = 60;
/// The principal that a build's role trusts.
const BUILDER: &str = "codebuild.amazonaws.com";

/// The input of an activity.
#[derive(Clone, Debug, PartialEq)]
pub struct BuildRequest {
    pub execution: String,
    pub wait: bool,
    /// The parameters of the task that starts the build.
    pub input: Value,
}

impl BuildRequest {
    /// Reads the input that `adapt_state_machines` gives a task. There is none if it has
    /// no parameters or cannot be read.
    pub fn parse(input: &[u8]) -> Option<Self> {
        let request = json::parse(input)?.json;
        Some(Self {
            execution: request.text_field("Execution")?,
            wait: match request.field("Wait") {
                None | Some(Json::Null) => false,
                Some(Json::Bool(wait)) => *wait,
                Some(_) => return None,
            },
            input: request.field("Input")?.clone().into(),
        })
    }
}

impl Template {
    /// Changes the definitions that the AWS Emulator cannot run, and reports any change:
    ///   - A task that starts a build becomes the activity that `open` returns.
    ///   - A JSONPath filter quotes the text it compares with. Step Functions accepts it
    ///     without quotes.
    pub fn adapt_state_machines(
        &mut self,
        selected: &[&str],
        mut open: impl FnMut() -> Result<String>,
    ) -> Result<bool> {
        let mut changed = false;
        let region = self.region.clone();
        if !selected.contains(&STATE_MACHINE) {
            return Ok(false);
        }
        self.change(&[STATE_MACHINE], |_, _, properties| {
            let mut flow = Workflow {
                region: &region,
                open: &mut open,
                changed: false,
                result: Ok(()),
            };
            if let Some(Value::Object(_)) = properties.get("Definition") {
                if let Some(machine) = properties.at_mut("Definition") {
                    flow.visit(machine, false);
                }
                changed |= flow.changed && flow.result.is_ok();
                return flow.result;
            }
            let (text, form) = definition(properties.at("DefinitionString"), &region);
            let Some(mut machine) = read_machine(&text)? else {
                return Ok(());
            };
            flow.visit(&mut machine, false);
            flow.result?;
            if flow.changed {
                let text = form.value(json::text(&machine, Html::Keep));
                properties.insert("DefinitionString".into(), text);
                changed = true;
            }
            Ok(())
        })?;
        Ok(changed)
    }

    /// Lets the identity that `builder` returns assume each role that CodeBuild may
    /// assume, and reports any change. Tenka runs builds and is not an AWS service to
    /// the AWS Emulator, which issues the credentials of the role.
    pub fn trust_builder(
        &mut self,
        selected: &[&str],
        mut builder: impl FnMut() -> Result<String>,
    ) -> Result<bool> {
        let mut changed = false;
        if !selected.contains(&ROLE) {
            return Ok(false);
        }
        self.change(&[ROLE], |_, _, properties| {
            let document = properties.at_mut("AssumeRolePolicyDocument");
            let Some(document) = document.and_then(FieldsMut::fields_mut) else {
                return Ok(());
            };
            let mut statements = match document.at("Statement") {
                Value::Array(statements) => statements.clone(),
                one @ Value::Object(_) => vec![one.clone()],
                _ => Vec::new(),
            };
            if !statements.iter().any(trusts_builds) {
                return Ok(());
            }
            statements.push(object([
                ("Effect", words("Allow")),
                ("Principal", object([("AWS", words(builder()?))])),
                ("Action", words("sts:AssumeRole")),
            ]));
            document.insert("Statement".into(), Value::Array(statements));
            changed = true;
            Ok(())
        })?;
        Ok(changed)
    }
}

fn trusts_builds(statement: &Value) -> bool {
    let services = statement.at("Principal").at("Service");
    is(statement.at("Effect"), "Allow")
        && (is(services, BUILDER) || items(services).iter().any(|one| is(one, BUILDER)))
}

/// Reads a state machine's definition. There is none if nothing in it can need Tenka.
/// The emulator owns errors in a definition.
fn read_machine(text: &str) -> Result<Option<Value>> {
    match json::parse(text.as_bytes()).map(|text| text.json) {
        Some(machine @ Json::Object(_)) => Ok(Some(machine.into())),
        Some(Json::Null) => Ok(None),
        _ if text.contains(BUILD_TASK) => refuse(
            "cannot read the definition that starts a build. Put each value that CloudFormation fills in inside a JSON string",
        ),
        _ => Ok(None),
    }
}

/// How a template states the text of a definition.
enum Form {
    Text,
    Sub,
    /// Fn::Sub with values of its own.
    SubWith(Value),
    /// The parts that only CloudFormation knows.
    Join(Vec<Value>),
}

/// A part of a text that only CloudFormation knows. The marks are private characters,
/// which have no meaning in a definition.
static HOLE: Pattern = LazyLock::new(|| pattern("\u{e000}([0-9]+)\u{e001}"));

impl Form {
    /// Turns a changed text back into a template value.
    fn value(self, text: String) -> Value {
        let holes = match self {
            Self::Text => return words(text),
            Self::Sub => return object([("Fn::Sub", words(text))]),
            Self::SubWith(own) => {
                return object([("Fn::Sub", Value::Array(vec![words(text), own]))]);
            }
            Self::Join(holes) => holes,
        };
        let mut parts = Vec::new();
        let mut end = 0;
        for found in HOLE.captures_iter(&text) {
            let index = found.get(1).and_then(|index| index.as_str().parse().ok());
            let hole = index.and_then(|index: usize| holes.get(index));
            // Anything else is the definition's own text.
            if let (Some(hole), Some(mark)) = (hole, found.get(0)) {
                parts.push(words(&text[end..mark.start()]));
                parts.push(hole.clone());
                end = mark.end();
            }
        }
        parts.push(words(&text[end..]));
        let join = vec![words(""), Value::Array(parts)];
        object([("Fn::Join", Value::Array(join))])
    }
}

/// The text of a definition.
fn definition(value: &Value, region: &str) -> (String, Form) {
    match (value, value.at("Fn::Sub")) {
        (Value::String(text), _) => return (text.clone(), Form::Text),
        (_, Value::String(text)) => return (text.clone(), Form::Sub),
        (_, Value::Array(parts)) => {
            if let [Value::String(text), own] = parts.as_slice() {
                return (text.clone(), Form::SubWith(own.clone()));
            }
        }
        _ => {}
    }
    let mut holes = Vec::new();
    let text = flatten(value, region, &mut holes);
    (text, Form::Join(holes))
}

fn flatten(value: &Value, region: &str, holes: &mut Vec<Value>) -> String {
    if let Some(text) = constant(value, region) {
        return text;
    }
    if let [Value::String(separator), Value::Array(parts)] = items(value.at("Fn::Join")) {
        let parts = parts.iter().map(|part| flatten(part, region, holes));
        return parts.collect::<Vec<_>>().join(separator);
    }
    holes.push(value.clone());
    format!("\u{e000}{}\u{e001}", holes.len() - 1)
}

/// Changes one definition.
struct Workflow<'a> {
    region: &'a str,
    open: &'a mut dyn FnMut() -> Result<String>,
    changed: bool,
    result: Result,
}

/// The fields whose content belongs to a service. Only names that end in `.$` hold a
/// path there.
const PAYLOAD: [&str; 5] = [
    "Parameters",
    "ResultSelector",
    "ItemSelector",
    "ItemBatcher",
    "Assign",
];

impl Workflow<'_> {
    /// Walks a definition. States can contain further machines, in the branches of a
    /// Parallel state and the iterator of a Map state.
    fn visit(&mut self, value: &mut Value, in_payload: bool) {
        let node = match value {
            Value::Array(items) => {
                return items
                    .iter_mut()
                    .for_each(|item| self.visit(item, in_payload));
            }
            Value::Object(node) => node,
            _ => return,
        };
        if !in_payload && let Err(error) = self.start_build(node) {
            self.result = Err(error);
        }
        for (name, child) in node {
            if !in_payload && name == "States" {
                for state in child.fields_mut().into_iter().flatten() {
                    self.visit(state.1, false);
                }
                continue;
            }
            if !in_payload && name == "Result" {
                continue; // Constant data.
            }
            let is_path = if in_payload {
                name.ends_with(".$")
            } else {
                name == "Variable" || name.ends_with("Path")
            };
            match child {
                Value::String(path) if is_path => {
                    let quoted = quote_filters(path);
                    self.changed |= quoted != *path;
                    *path = quoted;
                }
                _ => self.visit(child, in_payload || PAYLOAD.contains(&name.as_str())),
            }
        }
    }

    /// Changes a task that starts a build.
    fn start_build(&mut self, state: &mut Object) -> Result {
        let resource = constant(state.at("Resource"), self.region).unwrap_or_default();
        let waits = resource.ends_with(BUILD_AND_WAIT);
        if !waits && !resource.ends_with(BUILD_TASK) {
            return Ok(());
        }
        if !is_null(state.at("Arguments")) {
            return Err(Error::Text("tenka cannot start a build from a task that uses JSONata. Use JSONPath for the task".into()));
        }
        let activity = (self.open)()?;
        let input = state.remove("Parameters").filter(|input| !is_null(input));
        let parameters = object([
            ("Execution.$", words("$$.Execution.Id")),
            ("Wait", Value::Bool(waits)),
            ("Input", input.unwrap_or_else(|| object([]))),
        ]);
        state.insert("Resource".into(), words(activity));
        state.insert("Parameters".into(), parameters);
        state.remove("HeartbeatSecondsPath");
        state.remove("HeartbeatSeconds");
        // It must be shorter than the timeout.
        let limit = printed(state.at("TimeoutSeconds")).parse::<i64>();
        if limit.is_ok_and(|limit| limit <= BUILD_HEARTBEAT.into()) {
            return self.change();
        }
        let heartbeat = Value::Number(BUILD_HEARTBEAT.to_string());
        state.insert("HeartbeatSeconds".into(), heartbeat);
        self.change()
    }

    fn change(&mut self) -> Result {
        self.changed = true;
        Ok(())
    }
}

static PATH_FILTER: Pattern = LazyLock::new(|| pattern(r#"\[\?\((?:'[^']*'|"[^"]*"|[^'"])*?\)\]"#));
static COMPARISON: Pattern =
    LazyLock::new(|| pattern(r#"'[^']*'|"[^"]*"|([=!]=[\t\n\f\r ]*)([A-Za-z_][A-Za-z0-9_-]*)"#));

/// Puts quotes around the text that a filter compares with, as in
/// `$.items[?(@.name==first)]`.
fn quote_filters(path: &str) -> String {
    let quote = |found: &regex::Captures| match (found.get(1), found.get(2)) {
        (Some(operator), Some(text)) if !matches!(text.as_str(), "true" | "false" | "null") => {
            format!("{}'{}'", operator.as_str(), text.as_str())
        }
        _ => found[0].to_owned(),
    };
    let filters = PATH_FILTER.replace_all(path, |filter: &regex::Captures| {
        COMPARISON.replace_all(&filter[0], quote).into_owned()
    });
    filters.into_owned()
}
