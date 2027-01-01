//! Templates: their declarations, the values of their expressions and the
//! resources that they describe, in an order in which they can be written.
use super::{
    Failure, Result,
    call::Call,
    fail, internal,
    spec::{self, Bound, Kind as Action, Name, Type},
    store, value,
    value::{any_of, same, text},
    write::admits,
};
use crate::expression::{self as values, ExpressionValues};
use http::Request;
use rusqlite::Transaction;
use serde_json::{Map, Value, json};
use std::{
    collections::{BTreeMap, BTreeSet, HashMap},
    ops::Range,
    rc::Rc,
    time::Duration,
};
use tenka_sim_core::Host;
use tenka_sim_rules::{
    azure::{
        expression::{Dialect, Node, Value as Syntax, evaluate::Budget, evaluate::Data, parse},
        groups::LOCATIONS,
        template::{
            self as rules, Kind, Site, bounded, content_version, distinct, expression, member,
            members, own, source,
        },
    },
    policy::lower,
};

mod functions;

const PARAMETERS: usize = 256;
const VARIABLES: usize = 256;
const OUTPUTS: usize = 64;
/// Azure allows 800 resources.
const RESOURCES: usize = 100;
const ITERATIONS: i64 = 800;
const LEVELS: usize = 5;
const NAME: usize = 1024;
const OUTPUT_BYTES: usize = 128 << 10;
const REQUEST: usize = 256 << 10;

/// Everything that is known before the deployment shares one budget, so a
/// template that needs more is refused before the first write. Each resource
/// body that uses `reference`, and the outputs, then have one of their own.
const TIME: Duration = Duration::from_secs(5);
const STEPS: usize = 100_000;
const TEXT: usize = 4 << 20;
const LATE_STEPS: usize = 20_000;
const LATE_TEXT: usize = 1 << 20;

/// Why an expression has no value.
pub(super) enum Stop {
    /// The fault of the expression.
    Fault(String),
    /// It needs the state of a resource before any is deployed.
    Later,
    Failed(Box<Failure>),
}

type Outcome<T> = std::result::Result<T, Stop>;

impl From<String> for Stop {
    fn from(message: String) -> Self {
        Self::Fault(message)
    }
}

impl From<Failure> for Stop {
    fn from(failure: Failure) -> Self {
        Self::Failed(failure.into())
    }
}

fn invalid(message: impl std::fmt::Display) -> Failure {
    fail(
        400,
        "InvalidTemplate",
        format!("Deployment template validation failed: '{message}'."),
    )
}

/// Report the fault of an expression as the error of a template. Other errors
/// stay as they are.
fn language(stop: impl Into<Stop>, place: impl std::fmt::Display) -> Failure {
    match stop.into() {
        Stop::Fault(message) => fail(
            400,
            "InvalidTemplate",
            format!("Unable to process template language expressions for {place}. '{message}'"),
        ),
        Stop::Failed(failure) => *failure,
        Stop::Later => internal(),
    }
}

/// An expression that is evaluated while the resources are deployed.
struct Deferred {
    text: String,
    node: Rc<Node>,
    site: Rc<Site>,
}

struct Supplied {
    name: String,
    kind: Kind,
    value: Data,
}

/// A parameter or an output as answers show it.
fn shown(kind: Kind, value: &Data) -> Value {
    let mut out = json!({"type":kind.name()});
    if !kind.secure() {
        out["value"] = values::value(value);
    }
    out
}

struct Variable {
    value: Data,
    /// The value is the copy loop that defines the variable.
    repeated: bool,
    busy: bool,
    /// The value of the variable, and whether it has a secret.
    result: Option<(Data, bool)>,
}

struct Function {
    parameters: Vec<(String, Kind)>,
    output: Data,
    kind: Kind,
}

struct Output {
    name: String,
    kind: Kind,
    value: Data,
}

/// One resource of a template.
pub(super) struct Planned {
    symbol: String,
    repeat: String,
    index: usize,
    source: Data,
    site: Rc<Site>,
    /// The operation that creates a resource of the type.
    pub bound: &'static Bound,
    pub kind: &'static Type,
    pub names: Vec<String>,
    pub name: String,
    pub id: String,
    pub body: Data,
    /// The deferred expressions of the body.
    late: Range<usize>,
    /// The body as its provider receives it.
    pub data: Vec<u8>,
    /// The error of a deferred expression.
    pub fault: Option<Failure>,
    /// The body uses a secure parameter.
    pub secret: bool,
    pub after: Vec<usize>,
    /// Its condition does not hold, or it exists already.
    skipped: bool,
    existing: bool,
}

impl Planned {
    pub fn key(&self) -> String {
        lower(&self.id)
    }

    pub fn written(&self) -> bool {
        !self.skipped && !self.existing
    }

    fn names(&self, scope: &str) -> BTreeSet<String> {
        let key = self.key();
        let mut out = BTreeSet::from([
            key.strip_prefix(scope).unwrap_or(&key).to_owned(),
            lower(&self.name),
            lower(&format!("{}/{}", self.kind.full, self.name)),
            key,
        ]);
        if !self.symbol.is_empty() {
            out.insert(lower(&self.symbol));
        }
        out
    }
}

/// A resource that `reference` read.
#[derive(Clone)]
struct Seen {
    id: String,
    document: Data,
}

/// The evaluation of one template for one resource group.
pub(super) struct Deployment<'c> {
    pub call: &'c Call<'c>,
    pub tx: &'c Transaction<'c>,
    /// The request for the resources. The condition headers of the
    /// deployment do not apply to them.
    pub plain: Request<Vec<u8>>,
    pub name: &'c str,
    pub mode: String,
    pub level: String,
    template: Data,
    /// The template without secure values.
    pub public: Data,
    pub hash: String,
    symbolic: bool,
    pub group: Value,
    parameters: BTreeMap<String, Supplied>,
    variables: BTreeMap<String, Variable>,
    functions: HashMap<String, Rc<Function>>,
    pub resources: Vec<Planned>,
    pub order: Vec<usize>,
    /// The resources by each name that the template can call them, and by
    /// their copy loops. Names are in lower case.
    names: HashMap<String, Vec<usize>>,
    loops: HashMap<String, Vec<usize>>,
    outputs: Vec<Output>,
    /// The outputs as answers show them, once they are known.
    pub results: Option<Map<String, Value>>,
    parsed: HashMap<String, Rc<Node>>,
    open: Vec<Deferred>,
    /// A secure parameter was read.
    secret: bool,
    /// The function `reference` reads resources.
    running: bool,
    seen: HashMap<String, Seen>,
    /// When a rehearsal ends at the latest.
    pub until: Option<Duration>,
}

/// The check of a budget that ends after some time.
pub(super) fn clock(
    host: &dyn Host,
    most: Duration,
) -> impl FnMut() -> std::result::Result<(), String> + '_ {
    let mut until = None;
    move || {
        let now = host.elapsed();
        if now > *until.get_or_insert(now + most) {
            return Err("The expressions take longer than the simulator allows.".into());
        }
        Ok(())
    }
}

/// Run with the budget of everything that is known before a deployment.
pub(super) fn budgeted<T>(host: &dyn Host, run: impl FnOnce(&mut Budget<'_>) -> T) -> T {
    let mut check = clock(host, TIME);
    run(&mut Budget::new(STEPS, TEXT, &mut check).with_conversions(&ExpressionValues))
}

fn section(value: &Data, name: &str) -> Result<BTreeMap<String, Data>> {
    match member(value, name) {
        Data::Null => Ok(BTreeMap::new()),
        Data::Object(map) => {
            distinct(map, &format!("template property '{name}'")).map_err(invalid)?;
            Ok((**map).clone())
        }
        _ => Err(invalid(format_args!(
            "The template property '{name}' must be an object"
        ))),
    }
}

/// The members of a resource that ARM itself consumes.
const OWN_MEMBERS: [&str; 10] = [
    "type",
    "apiVersion",
    "name",
    "dependsOn",
    "condition",
    "copy",
    "comments",
    "metadata",
    "resources",
    "existing",
];

fn label(repeat: &Data) -> Option<&str> {
    match member(repeat, "name") {
        Data::Text(text) if !text.is_empty() => Some(text),
        _ => None,
    }
}

fn is_true(value: &Data) -> bool {
    *value == Data::Boolean(true)
}

/// One declared resource, where it stands and what it is a child of.
struct Declared<'a> {
    source: &'a Data,
    symbol: &'a str,
    parent: Option<usize>,
    level: usize,
    site: &'a Rc<Site>,
}

impl<'c> Deployment<'c> {
    /// Evaluate a template up to the point where the first resource would be
    /// written.
    pub fn new(
        call: &'c Call<'c>,
        tx: &'c Transaction<'c>,
        b: &mut Budget<'_>,
        properties: &Value,
        hash: String,
    ) -> Result<Self> {
        let mut plain = Request::new(Vec::new());
        plain.uri_mut().clone_from(call.request.uri());
        if let Some(host) = call.request.headers().get("host") {
            plain.headers_mut().insert("host", host.clone());
        }
        let mut out = Self {
            call,
            tx,
            plain,
            name: call.values.get("deploymentName").map_or("", String::as_str),
            mode: text(properties, "mode").into(),
            level: text(properties, "validationLevel").into(),
            template: values::data(&properties["template"]),
            public: Data::Null,
            hash,
            symbolic: false,
            group: call.group_document(tx)?,
            parameters: BTreeMap::new(),
            variables: BTreeMap::new(),
            functions: HashMap::new(),
            resources: Vec::new(),
            order: Vec::new(),
            names: HashMap::new(),
            loops: HashMap::new(),
            outputs: Vec::new(),
            results: None,
            parsed: HashMap::new(),
            open: Vec::new(),
            secret: false,
            running: false,
            seen: HashMap::new(),
            until: None,
        };
        let supplied = match &properties["parameters"] {
            Value::Object(map) => map
                .iter()
                .map(|(k, v)| (k.clone(), values::data(v)))
                .collect(),
            _ => BTreeMap::new(),
        };
        out.load(b, &supplied)?;
        out.expand(b)?;
        out.declare_outputs(b)?;
        Ok(out)
    }

    /// Read the declarations of the template and the supplied parameters.
    fn load(&mut self, b: &mut Budget<'_>, supplied: &BTreeMap<String, Data>) -> Result<()> {
        let t = self.template.clone();
        members(
            &t,
            "template",
            &[
                "$schema",
                "contentVersion",
                "languageVersion",
                "metadata",
                "parameters",
                "variables",
                "functions",
                "resources",
                "outputs",
            ],
        )
        .map_err(invalid)?;
        let schema = match member(&t, "$schema") {
            Data::Text(text) => source(&Data::Text(text.clone())),
            _ => String::new(),
        };
        let full = matches!(member(&t, "$schema"), Data::Text(text)
            if lower(text).contains("/deploymenttemplate.json"));
        if !full {
            return Err(invalid(format_args!(
                "The template $schema '{schema}' is not a resource group deployment template schema"
            )));
        }
        if !matches!(member(&t, "contentVersion"), Data::Text(text) if content_version(text)) {
            return Err(invalid(
                "The template contentVersion must have the form 1.0.0.0",
            ));
        }
        if let Some(version) = t.member("languageVersion")
            && !matches!(version, Data::Text(text) if matches!(text.as_ref(), "1.0" | "2.0"))
        {
            return Err(invalid(format_args!(
                "The template languageVersion '{}' is not supported by the simulator",
                source(version)
            )));
        }
        self.load_functions()?;
        self.load_variables()?;
        self.load_parameters(b, supplied)
    }

    fn load_functions(&mut self) -> Result<()> {
        let template = self.template.clone();
        let namespaces = match member(&template, "functions") {
            Data::Null => return Ok(()),
            Data::Array(list) => list,
            _ => {
                return Err(invalid(
                    "The template property 'functions' must be an array",
                ));
            }
        };
        for namespace in namespaces.iter() {
            if !matches!(namespace, Data::Object(_)) {
                return Err(invalid(
                    "Every entry of the template property 'functions' must be an object",
                ));
            }
            let prefix = match member(namespace, "namespace") {
                Data::Null => None,
                Data::Text(text) => Some(text.to_string()),
                other => Some(values::value(other).to_string()),
            };
            for (name, definition) in section(namespace, "members")? {
                let output = Data::object(section(&definition, "output")?);
                let (Some(kind), Some(prefix)) = (Kind::named(member(&output, "type")), &prefix)
                else {
                    return Err(invalid(format_args!(
                        "The user-defined function '{name}' needs a namespace and an output type"
                    )));
                };
                let mut parameters = Vec::new();
                if let Data::Array(declared) = member(&definition, "parameters") {
                    for parameter in declared.iter() {
                        match (own(parameter, "name"), Kind::named(own(parameter, "type"))) {
                            (Data::Text(label), Some(kind)) if !label.is_empty() => {
                                parameters.push((label.to_string(), kind));
                            }
                            _ => {
                                return Err(invalid(format_args!(
                                    "The user-defined function '{name}' has a parameter without a name or type"
                                )));
                            }
                        }
                    }
                }
                let function = Function {
                    parameters,
                    output: own(&output, "value").clone(),
                    kind,
                };
                self.functions
                    .insert(lower(&format!("{prefix}.{name}")), function.into());
            }
        }
        Ok(())
    }

    fn load_variables(&mut self) -> Result<()> {
        for (name, value) in section(&self.template, "variables")? {
            if !same(&name, "copy") {
                self.declare_variable(&name, value, false)?;
                continue;
            }
            let Data::Array(loops) = value else {
                return Err(invalid("The variable 'copy' must be an array of loops"));
            };
            for repeat in loops.iter() {
                let name = label(repeat)
                    .ok_or_else(|| invalid("A copy loop of the template variables has no name"))?;
                self.declare_variable(name, repeat.clone(), true)?;
            }
        }
        if self.variables.len() > VARIABLES {
            return Err(invalid(format_args!(
                "The number of template variables limit exceeded. Limit: {VARIABLES} and actual: {}",
                self.variables.len()
            )));
        }
        Ok(())
    }

    fn declare_variable(&mut self, name: &str, value: Data, repeated: bool) -> Result<()> {
        let variable = Variable {
            value,
            repeated,
            busy: false,
            result: None,
        };
        match self.variables.insert(lower(name), variable) {
            Some(_) => Err(invalid(format_args!(
                "The template variable '{name}' is defined twice"
            ))),
            None => Ok(()),
        }
    }

    fn load_parameters(
        &mut self,
        b: &mut Budget<'_>,
        supplied: &BTreeMap<String, Data>,
    ) -> Result<()> {
        let declared = section(&self.template, "parameters")?;
        if declared.len() > PARAMETERS {
            return Err(invalid(format_args!(
                "The number of template parameters limit exceeded. Limit: {PARAMETERS} and actual: {}",
                declared.len()
            )));
        }
        distinct(supplied, "deployment parameters").map_err(invalid)?;
        self.public = rules::public(&self.template, &declared);
        let (all, given) = (
            Data::object(declared.clone()),
            Data::object(supplied.clone()),
        );
        let unknown: Vec<&str> = supplied
            .keys()
            .filter(|name| all.member(name).is_none())
            .map(String::as_str)
            .collect();
        if !unknown.is_empty() {
            let known: Vec<&str> = declared.keys().map(String::as_str).collect();
            return Err(invalid(format_args!(
                "The template parameters '{}' in the parameters file are not valid; they are not present in the original template and can therefore not be provided at deployment time. The only supported parameters for this template are '{}'. Please see https://aka.ms/arm-pass-parameter-values for usage details.",
                unknown.join(", "),
                known.join(", ")
            )));
        }
        // A default value may use other parameters, so supplied values come
        // first and defaults are evaluated until no more can be.
        let mut pending = Vec::new();
        for (name, declaration) in &declared {
            if !matches!(declaration, Data::Object(_)) {
                return Err(invalid(format_args!(
                    "The template parameter '{name}' must be an object"
                )));
            }
            members(
                declaration,
                &format!("template parameter '{name}'"),
                &[
                    "type",
                    "defaultValue",
                    "allowedValues",
                    "minValue",
                    "maxValue",
                    "minLength",
                    "maxLength",
                    "metadata",
                    "nullable",
                ],
            )
            .map_err(invalid)?;
            let declared_kind = own(declaration, "type");
            let kind = Kind::named(declared_kind).ok_or_else(|| {
                invalid(format_args!(
                    "The template parameter '{name}' has the unsupported type '{}'",
                    source(declared_kind)
                ))
            })?;
            let Some(entry) = given.member(name) else {
                pending.push((name, declaration, kind));
                continue;
            };
            match entry {
                Data::Object(members) if members.len() == 1 && members.contains_key("value") => {
                    self.supply(b, name, declaration, kind, members["value"].clone())?;
                }
                _ => {
                    return Err(invalid(format_args!(
                        "The template parameter '{name}' must have exactly a 'value'; Key Vault references and parameter expressions are not supported by the simulator"
                    )));
                }
            }
        }
        let site = Rc::new(Site {
            default: true,
            fixed: true,
            ..Site::default()
        });
        while !pending.is_empty() {
            let mut waiting = Vec::new();
            let mut failure = None;
            for &(name, declaration, kind) in &pending {
                let Some(value) = declaration.member("defaultValue") else {
                    if is_true(own(declaration, "nullable")) {
                        self.keep(name, kind, Data::Null);
                        continue;
                    }
                    return Err(invalid(format_args!(
                        "The value for the template parameter '{name}' at line '1' and column '1' is not provided. Please see https://aka.ms/arm-create-parameter-file for usage details."
                    )));
                };
                match self.evaluate(b, value, &site) {
                    Ok(value) => self.supply(b, name, declaration, kind, value)?,
                    Err(stop) => {
                        let fault = matches!(stop, Stop::Fault(_));
                        let place =
                            format_args!("the default value of the template parameter '{name}'");
                        let error = language(stop, place);
                        if !fault {
                            return Err(error);
                        }
                        waiting.push((name, declaration, kind));
                        failure = Some(error);
                    }
                }
            }
            match failure {
                Some(failure) if waiting.len() == pending.len() => return Err(failure),
                _ => pending = waiting,
            }
        }
        Ok(())
    }

    fn keep(&mut self, name: &str, kind: Kind, value: Data) {
        let name = name.to_owned();
        self.parameters
            .insert(lower(&name), Supplied { name, kind, value });
    }

    /// Check the value of a parameter against its declaration.
    fn supply(
        &mut self,
        b: &mut Budget<'_>,
        name: &str,
        declaration: &Data,
        kind: Kind,
        value: Data,
    ) -> Result<()> {
        let refused = |reason: &str| {
            invalid(format_args!(
                "The provided value for the template parameter '{name}' is not valid. {reason} Please see https://aka.ms/arm-parameter-file for usage details."
            ))
        };
        let place =
            |error: String| language(error, format_args!("the template parameter '{name}'"));
        // A value can share members and be far larger than its expression,
        // and answers and records write it out.
        b.measure(&value).map_err(place)?;
        if value == Data::Null && is_true(own(declaration, "nullable")) {
            self.keep(name, kind, value);
            return Ok(());
        }
        if !kind.accepts(&value) {
            return Err(refused(&format!(
                "Expected a value of type '{}'.",
                kind.name()
            )));
        }
        if let Some(allowed) = declaration.member("allowedValues") {
            let list = match allowed {
                Data::Array(list) => list.as_slice(),
                _ => &[],
            };
            let candidates = match &value {
                Data::Array(items) => items.as_slice(),
                one => std::slice::from_ref(one),
            };
            for candidate in candidates {
                let mut found = false;
                for item in list {
                    found = b.equal(item, candidate).map_err(place)?;
                    if found {
                        break;
                    }
                }
                if !found {
                    return Err(refused(
                        "The parameter value is not part of the allowed value(s).",
                    ));
                }
            }
        }
        bounded(declaration, &value).map_err(|(declared, reason)| {
            if declared {
                invalid(format_args!("The template parameter '{name}' {reason}"))
            } else {
                refused(&reason)
            }
        })?;
        self.keep(name, kind, value);
        Ok(())
    }

    /// The syntax of an expression, kept for repeated evaluation.
    fn parse(&mut self, text: &str) -> Outcome<Rc<Node>> {
        if let Some(node) = self.parsed.get(text) {
            return Ok(node.clone());
        }
        let node = Rc::new(parse(text, Dialect::Template)?);
        self.parsed.insert(text.into(), node.clone());
        Ok(node)
    }

    /// The value of a text of the template.
    fn text(&mut self, b: &mut Budget<'_>, text: &str, site: &Rc<Site>) -> Outcome<Data> {
        let Some(inner) = expression(text) else {
            let literal = text.strip_prefix('[').filter(|rest| rest.starts_with('['));
            return Ok(Data::Text(literal.unwrap_or(text).into()));
        };
        let node = self.parse(inner)?;
        match self.compute(b, &node, site) {
            Err(Stop::Later) => {
                // What-if shows the text in place of each value that is not
                // known yet.
                b.grow(text.len())?;
                self.open.push(Deferred {
                    text: text.into(),
                    node,
                    site: site.clone(),
                });
                Ok(Data::Deferred(self.open.len() - 1))
            }
            other => other,
        }
    }

    /// Replace every expression inside of a value and repeat the copy loops
    /// of its objects.
    fn evaluate(&mut self, b: &mut Budget<'_>, value: &Data, site: &Rc<Site>) -> Outcome<Data> {
        b.step(1)?;
        match value {
            Data::Text(text) => self.text(b, text, site),
            Data::Array(items) => Ok(Data::array(
                items
                    .iter()
                    .map(|item| self.evaluate(b, item, site))
                    .collect::<Outcome<_>>()?,
            )),
            Data::Object(map) => {
                let mut out = BTreeMap::new();
                for (key, item) in map.iter() {
                    if let Data::Array(loops) = item
                        && same(key, "copy")
                    {
                        for repeat in loops.iter() {
                            let name = label(repeat).ok_or_else(|| {
                                "A copy loop of a property has no name.".to_owned()
                            })?;
                            out.insert(name.into(), self.repeat(b, name, repeat, site)?);
                        }
                        continue;
                    }
                    let Data::Text(name) = self.text(b, key, site)? else {
                        return Err(Stop::Fault(format!(
                            "The property name '{key}' must evaluate to a string before the deployment."
                        )));
                    };
                    let item = self.evaluate(b, item, site)?;
                    out.insert(name.to_string(), item);
                }
                Ok(Data::object(out))
            }
            other => Ok(other.clone()),
        }
    }

    fn iterations(
        &mut self,
        b: &mut Budget<'_>,
        label: &str,
        count: &Data,
        site: &Site,
    ) -> Outcome<usize> {
        match self.evaluate(b, count, &site.fixed().into())? {
            Data::Integer(n) if (0..=ITERATIONS).contains(&n) => Ok(n as usize),
            _ => Err(Stop::Fault(format!(
                "The count of the copy loop '{label}' must be an integer from 0 to {ITERATIONS}."
            ))),
        }
    }

    /// Evaluate the input of a copy loop once for each iteration.
    fn repeat(
        &mut self,
        b: &mut Budget<'_>,
        label: &str,
        repeat: &Data,
        site: &Rc<Site>,
    ) -> Outcome<Data> {
        members(
            repeat,
            &format!("copy loop '{label}'"),
            &["name", "count", "input"],
        )
        .map_err(invalid)?;
        let count = self.iterations(b, label, member(repeat, "count"), site)?;
        let input = own(repeat, "input");
        (0..count)
            .map(|i| self.evaluate(b, input, &site.inside(label, i).into()))
            .collect::<Outcome<_>>()
            .map(Data::array)
    }

    /// Evaluate what has to be known before the deployment starts.
    fn known(
        &mut self,
        b: &mut Budget<'_>,
        place: impl std::fmt::Display,
        value: &Data,
        site: &Site,
    ) -> Result<Data> {
        self.evaluate(b, value, &site.fixed().into())
            .map_err(|stop| language(stop, place))
    }

    /// Turn the declared resources into single ones in a deployable order.
    fn expand(&mut self, b: &mut Budget<'_>) -> Result<()> {
        let template = self.template.clone();
        let site = Rc::new(Site::default());
        let declare = |source, symbol| Declared {
            source,
            symbol,
            parent: None,
            level: 0,
            site: &site,
        };
        match member(&template, "resources") {
            Data::Array(declared) => {
                for source in declared.iter() {
                    self.declare(b, &declare(source, ""))?;
                }
            }
            Data::Object(declared) => {
                if *member(&template, "languageVersion") != Data::Text("2.0".into()) {
                    return Err(invalid(
                        "Resources with symbolic names need languageVersion 2.0",
                    ));
                }
                self.symbolic = true;
                for (symbol, source) in declared.iter() {
                    self.declare(b, &declare(source, symbol))?;
                }
            }
            _ => {
                return Err(invalid("The template property 'resources' is required"));
            }
        }
        let mut seen = BTreeSet::new();
        for p in self.resources.iter().filter(|p| p.written()) {
            if !seen.insert(p.key()) {
                return Err(invalid(format_args!(
                    "The resource '{}' at line '1' and column '1' is defined multiple times in a template. Please see https://aka.ms/arm-syntax-resources for usage details.",
                    p.id
                )));
            }
        }
        self.index();
        for at in 0..self.resources.len() {
            self.dependencies(b, at)?;
        }
        let after: Vec<Vec<usize>> = self.resources.iter().map(|p| p.after.clone()).collect();
        self.order = rules::order(&after).map_err(|at| {
            invalid(format_args!(
                "Circular dependency detected on resource: '{}'. Please see https://aka.ms/arm-syntax-resources for usage details.",
                self.resources[at].id
            ))
        })?;
        Ok(())
    }

    /// Add the resources of one declaration and of its children.
    fn declare(&mut self, b: &mut Budget<'_>, d: &Declared<'_>) -> Result<()> {
        if !matches!(d.source, Data::Object(_)) || d.level >= LEVELS {
            return Err(invalid(format_args!(
                "Every template resource must be an object, and child resources nest at most {LEVELS} levels"
            )));
        }
        let repeat = match member(d.source, "copy") {
            Data::Null => return self.instance(b, d, "", 0),
            repeat @ Data::Object(_) => repeat,
            _ => {
                return Err(invalid("The copy loop of a resource must be an object"));
            }
        };
        if d.parent.is_some() {
            return Err(invalid(
                "A copy loop is not supported for a child resource inside its parent",
            ));
        }
        members(
            repeat,
            "resource copy loop",
            &["name", "count", "mode", "batchSize"],
        )
        .map_err(invalid)?;
        let label = label(repeat).ok_or_else(|| invalid("A resource copy loop has no name"))?;
        let count = self
            .iterations(b, label, member(repeat, "count"), d.site)
            .map_err(|stop| language(stop, format_args!("the copy loop '{label}'")))?;
        let serial = match member(repeat, "mode") {
            Data::Null => false,
            Data::Text(mode) if any_of(mode, &["serial", "parallel"]) => same(mode, "serial"),
            _ => {
                return Err(invalid(format_args!(
                    "The mode of the copy loop '{label}' must be serial or parallel"
                )));
            }
        };
        let size = match member(repeat, "batchSize") {
            Data::Null => 1,
            Data::Integer(n) => usize::try_from(*n).unwrap_or(0),
            _ => {
                return Err(invalid(format_args!(
                    "The batchSize of the copy loop '{label}' must be an integer"
                )));
            }
        };
        if serial && !(1..=count.max(1)).contains(&size) {
            return Err(invalid(format_args!(
                "The batchSize of the copy loop '{label}' must be from 1 to its count"
            )));
        }
        let first = self.resources.len();
        for i in 0..count {
            let mut inner = d.site.inside(label, i);
            inner.active = lower(label);
            let start = self.resources.len();
            let one = Declared {
                parent: None,
                site: &inner.into(),
                ..*d
            };
            self.instance(b, &one, label, i)?;
            if serial && i >= size {
                // A batch waits for every resource of the batches before it.
                let before = (first..start)
                    .take_while(|before| self.resources[*before].index < i / size * size);
                let before: Vec<usize> = before.collect();
                self.resources[start].after.extend(before);
            }
        }
        Ok(())
    }

    fn instance(
        &mut self,
        b: &mut Budget<'_>,
        d: &Declared<'_>,
        repeat: &str,
        index: usize,
    ) -> Result<()> {
        let resource = d.source;
        if self.resources.len() >= RESOURCES {
            return Err(invalid(format_args!(
                "The template has more than the {RESOURCES} resources the simulator allows"
            )));
        }
        if let Data::Object(map) = resource {
            distinct(map, "template resource").map_err(invalid)?;
        }
        if *member(resource, "scope") != Data::Null {
            return Err(invalid(
                "The simulator does not support the member scope of a template resource",
            ));
        }
        let existing = match member(resource, "existing") {
            Data::Null => false,
            Data::Boolean(existing) if self.symbolic => *existing,
            _ => {
                return Err(invalid(
                    "The member existing of a template resource must be a boolean and needs languageVersion 2.0",
                ));
            }
        };
        let literal = |name| match member(resource, name) {
            Data::Text(text) if expression(text).is_none() => Some(text.to_string()),
            _ => None,
        };
        let (Some(mut kind), Some(version)) = (literal("type"), literal("apiVersion")) else {
            return Err(invalid(
                "Every template resource needs a literal type and apiVersion",
            ));
        };
        let place = format!("the resource name of type '{kind}'");
        let mut name = match self.known(b, place, member(resource, "name"), d.site)? {
            Data::Text(name) => name.to_string(),
            _ => String::new(),
        };
        if let Some(parent) = d.parent.map(|at| &self.resources[at]) {
            kind = format!("{}/{kind}", parent.kind.full);
            name = format!("{}/{name}", parent.name);
        }
        let mut p = self.address(resource, kind, &version, name)?;
        p.symbol = d.symbol.into();
        p.repeat = repeat.into();
        p.index = index;
        p.site = d.site.clone();
        let place = format!("the condition of the resource '{}'", p.id);
        p.skipped = match self.known(b, place, member(resource, "condition"), d.site)? {
            Data::Null | Data::Boolean(true) => false,
            Data::Boolean(false) => true,
            Data::Text(text) if matches!(text.as_ref(), "true" | "True") => false,
            Data::Text(text) if matches!(text.as_ref(), "false" | "False") => true,
            _ => {
                return Err(invalid(format_args!(
                    "The condition of the resource '{}' must be a boolean",
                    p.id
                )));
            }
        };
        p.existing = existing;
        if !p.skipped {
            self.accepted(&p)?;
        }
        if p.written() {
            self.content(b, &mut p)?;
        }
        let id = p.id.clone();
        self.resources.push(p);
        let parent = Some(self.resources.len() - 1);
        match member(resource, "resources") {
            Data::Null => Ok(()),
            Data::Array(children) => children.iter().try_for_each(|source| {
                let child = Declared {
                    source,
                    symbol: "",
                    parent,
                    level: d.level + 1,
                    site: d.site,
                };
                self.declare(b, &child)
            }),
            _ => Err(invalid(format_args!(
                "The child resources of '{id}' must be an array"
            ))),
        }
    }

    /// Evaluate the members of a resource that its provider receives. As in
    /// Azure, only its properties may use `reference`.
    fn content(&mut self, b: &mut Budget<'_>, p: &mut Planned) -> Result<()> {
        let open = self.open.len();
        self.secret = false;
        let mut body = BTreeMap::new();
        let fixed = Rc::new(p.site.fixed());
        if let Data::Object(map) = &p.source {
            for (name, item) in map.iter().filter(|(name, _)| !any_of(name, &OWN_MEMBERS)) {
                let site = if same(name, "properties") {
                    &p.site
                } else {
                    &fixed
                };
                let value = self
                    .evaluate(b, item, site)
                    .map_err(|stop| language(stop, format_args!("the resource '{}'", p.id)))?;
                body.insert(name.clone(), value);
            }
        }
        p.body = Data::object(body);
        p.secret = self.secret;
        p.late = open..self.open.len();
        if p.late.is_empty() {
            p.data = encoded(b, &p.id, &p.body)?;
            return Ok(());
        }
        b.measure(&p.body)
            .map_err(|error| language(error, format_args!("the resource '{}'", p.id)))
    }

    /// Evaluate one resource body, or the outputs, while the resources are
    /// deployed.
    pub fn late<T>(&mut self, run: impl FnOnce(&mut Self, &mut Budget<'_>) -> T) -> T {
        let host = self.call.host;
        let most = match self.until {
            Some(until) => until.saturating_sub(host.elapsed()).min(TIME),
            None => TIME,
        };
        self.running = true;
        self.seen.clear();
        let mut check = clock(host, most);
        let mut budget =
            Budget::new(LATE_STEPS, LATE_TEXT, &mut check).with_conversions(&ExpressionValues);
        run(self, &mut budget)
    }

    /// Evaluate the deferred expressions of a body. Their fault belongs to
    /// the resource. Any other error ends the deployment.
    pub fn settle(&mut self, at: usize) -> Result<()> {
        let p = &self.resources[at];
        if p.late.is_empty() {
            return Ok(());
        }
        let (id, body) = (p.id.clone(), p.body.clone());
        self.secret = p.secret;
        let result = self.late(|d, b| {
            let body = d
                .settled(b, &body)
                .map_err(|stop| language(stop, format_args!("the resource '{id}'")))?;
            encoded(b, &id, &body)
        });
        let p = &mut self.resources[at];
        p.secret = self.secret;
        match result {
            Ok(data) => p.data = data,
            Err(error) if error.status == 500 => return Err(error),
            Err(fault) => p.fault = Some(fault),
        }
        Ok(())
    }

    /// Replace the deferred expressions inside of a value by their results.
    fn settled(&mut self, b: &mut Budget<'_>, value: &Data) -> Outcome<Data> {
        b.step(1)?;
        match value {
            Data::Deferred(at) => {
                let late = &self.open[*at];
                let (node, site) = (late.node.clone(), late.site.clone());
                self.compute(b, &node, &site)
            }
            Data::Array(items) => items
                .iter()
                .map(|item| self.settled(b, item))
                .collect::<Outcome<_>>()
                .map(Data::array),
            Data::Object(map) => map
                .iter()
                .map(|(name, item)| Ok((name.clone(), self.settled(b, item)?)))
                .collect::<Outcome<_>>()
                .map(Data::object),
            other => Ok(other.clone()),
        }
    }

    /// The error of a deployment because of some of its resources.
    pub fn refused(&self, details: Vec<Failure>) -> Failure {
        let id = match self.call.uuid() {
            Ok(id) => id,
            Err(failure) => return failure,
        };
        let mut out = fail(
            400,
            "InvalidTemplateDeployment",
            format!(
                "The template deployment '{}' is not valid according to the validation procedure. The tracking id is '{id}'. See inner errors for details.",
                self.name
            ),
        );
        out.details = details;
        out
    }

    /// Find the create operation and the resource ID that a type, an
    /// api-version and a name stand for.
    fn address(
        &self,
        resource: &Data,
        kind: String,
        version: &str,
        name: String,
    ) -> Result<Planned> {
        let given = source(member(resource, "name"));
        if name.is_empty() || name.len() > NAME {
            return Err(invalid(format_args!(
                "The resource name '{given}' of type '{kind}' must be a string of 1 to {NAME} characters"
            )));
        }
        let refused = |code: &str, message: String| self.refused(vec![fail(400, code, message)]);
        let (namespace, path) = kind.split_once('/').unwrap_or((&kind, ""));
        if !spec::serves(namespace) {
            return Err(refused(
                "InvalidResourceNamespace",
                format!(
                    "The resource namespace '{namespace}' of the type '{kind}' is invalid or not served by the simulator."
                ),
            ));
        }
        let t = spec::find_type(&lower(&kind))
            .filter(|t| !t.group)
            .ok_or_else(|| {
                refused(
                    "InvalidResourceType",
                    format!(
                        "The resource type '{path}' could not be found in the namespace '{namespace}' for the templates the simulator deploys."
                    ),
                )
            })?;
        let provider = t.provider();
        if provider.version != version {
            return Err(refused(
                "NoRegisteredProviderFound",
                format!(
                    "No registered resource provider found for API version '{version}' for type '{path}'. The supported api-versions are '{}'. The supported locations are '{}'.",
                    provider.version,
                    LOCATIONS.join(", ")
                ),
            ));
        }
        let bound = t.operation(Action::Put).ok_or_else(|| {
            refused(
                "InvalidResourceType",
                format!(
                    "The resource type '{path}' of the namespace '{namespace}' has no operation that creates a resource."
                ),
            )
        })?;
        let mut names: Vec<String> = name.split('/').map(String::from).collect();
        let segments: Vec<&str> = t.spec.name.split('/').collect();
        if names.len() != segments.len() || names.iter().any(String::is_empty) {
            return Err(invalid(format_args!(
                "The template resource '{given}' for type '{}' at line '1' and column '1' has incorrect segment lengths. A nested resource type must have identical number of segments as its resource name. A root resource type must have segment length one greater than its resource name. Please see https://aka.ms/arm-syntax-resources for usage details.",
                t.full
            )));
        }
        for (i, name) in bound.names.iter().enumerate() {
            // The name of a type with one resource is part of its path.
            let Name::Fixed(word) = name else { continue };
            if !same(&names[i], word) {
                return Err(refused(
                    "InvalidResourceName",
                    format!(
                        "The resource name '{given}' is not valid for the type '{}': segment {} must be '{word}'.",
                        t.full,
                        i + 1
                    ),
                ));
            }
            names[i].clone_from(word);
        }
        let mut id = format!(
            "{}/providers/{}",
            text(&self.group, "id"),
            provider.namespace
        );
        for (segment, name) in segments.iter().zip(&names) {
            id.push_str(&format!("/{segment}/{name}"));
        }
        Ok(Planned {
            symbol: String::new(),
            repeat: String::new(),
            index: 0,
            source: resource.clone(),
            site: Rc::default(),
            bound,
            kind: t,
            names,
            name,
            id,
            body: Data::Null,
            late: 0..0,
            data: Vec::new(),
            fault: None,
            secret: false,
            after: Vec::new(),
            skipped: false,
            existing: false,
        })
    }

    /// Check the names that the provider would refuse, so that a bad name
    /// writes nothing.
    fn accepted(&self, p: &Planned) -> Result<()> {
        let parameters = &p.bound.op.parameters;
        let variables = p.bound.names.iter().zip(&p.names).all(|(name, given)| {
            let Name::Variable(name) = name else {
                return true;
            };
            parameters
                .iter()
                .filter(|p| p.name == *name)
                .all(|p| value::parameter(p, given).is_ok())
        });
        let mut types = p.kind.chain().into_iter().zip(&p.names);
        if variables && types.all(|(t, name)| admits(t, name).is_ok()) {
            return Ok(());
        }
        Err(self.refused(vec![fail(
            400,
            "InvalidResourceName",
            format!(
                "The resource name '{}' is not valid for the type '{}'.",
                source(member(&p.source, "name")),
                p.kind.full
            ),
        )]))
    }

    /// Map each name that the template can call a resource to its resources:
    /// a symbolic name, a resource name, the type with the name in both
    /// official orders, or a resource ID. A search then costs one lookup.
    fn index(&mut self) {
        let scope = lower(&format!("{}/providers/", text(&self.group, "id")));
        for (i, p) in self.resources.iter().enumerate() {
            for name in p.names(&scope) {
                self.names.entry(name).or_default().push(i);
            }
            if !p.repeat.is_empty() {
                self.loops.entry(lower(&p.repeat)).or_default().push(i);
            }
        }
    }

    /// The resources that a name stands for, paid for by the search.
    fn named(&self, b: &mut Budget<'_>, name: &str) -> Outcome<Vec<usize>> {
        b.grow(name.len())?;
        let found = self.names.get(&lower(name)).cloned().unwrap_or_default();
        b.step(1 + found.len())?;
        Ok(found)
    }

    /// Resolve `dependsOn`, and the dependencies that follow from calls of
    /// `reference` with a resource of the template.
    fn dependencies(&mut self, b: &mut Budget<'_>, at: usize) -> Result<()> {
        let p = &self.resources[at];
        let (id, site, late) = (p.id.clone(), p.site.clone(), p.late.clone());
        let declared = member(&p.source, "dependsOn").clone();
        let mut after = p.after.clone();
        let place = format!("the dependencies of the resource '{id}'");
        let value = self.known(b, &place, &declared, &site)?;
        let list = match &value {
            Data::Null => &[],
            Data::Array(list) => list.as_slice(),
            _ => {
                return Err(invalid(format_args!(
                    "The dependsOn of the resource '{id}' must be an array"
                )));
            }
        };
        for (i, item) in list.iter().enumerate() {
            let name = match item {
                Data::Text(name) => name.as_ref(),
                _ => "",
            };
            let found = self.named(b, name).map_err(|stop| language(stop, &place))?;
            let repeated = self.loops.get(&lower(name)).map_or(&[][..], Vec::as_slice);
            b.step(repeated.len())
                .map_err(|error| language(error, &place))?;
            if found.is_empty() && repeated.is_empty() {
                let shown = match &declared {
                    Data::Array(entries) => entries.get(i).unwrap_or(&declared),
                    _ => &declared,
                };
                return Err(invalid(format_args!(
                    "The resource '{}' is not defined in the template. Please see https://aka.ms/arm-syntax-resources for usage details.",
                    source(shown)
                )));
            }
            after.extend(found);
            after.extend(repeated);
        }
        for late in late {
            self.implicit(b, late, &mut after)
                .map_err(|stop| language(stop, format_args!("the resource '{id}'")))?;
        }
        // The dependency on a resource that is not deployed is dropped.
        let mut seen = BTreeSet::new();
        after.retain(|i| *i != at && self.resources[*i].written() && seen.insert(*i));
        self.resources[at].after = after;
        Ok(())
    }

    /// Add the resources of the template that an expression refers to.
    fn implicit(&mut self, b: &mut Budget<'_>, late: usize, after: &mut Vec<usize>) -> Outcome<()> {
        let Deferred { node, site, .. } = &self.open[late];
        let (node, site) = (node.clone(), site.clone());
        let mut result = Ok(());
        node.visit(&mut |n| {
            let Syntax::Call { name, args } = &n.value else {
                return;
            };
            let (true, Some(first), Ok(())) = (
                matches!(name.as_str(), "reference" | "references"),
                args.first(),
                &result,
            ) else {
                return;
            };
            let value = self.compute(b, first, &site);
            if let Some(spent) = b.spent() {
                result = Err(Stop::Fault(spent.into()));
                return;
            }
            result = match value {
                Ok(Data::Text(name)) if !name.starts_with('/') => {
                    self.named(b, &name).map(|found| after.extend(found))
                }
                // A branch that is not taken may name nothing.
                Ok(_) | Err(Stop::Fault(_) | Stop::Later) => Ok(()),
                Err(failed) => Err(failed),
            };
        });
        result
    }

    /// Check the outputs and evaluate what is known before the deployment.
    fn declare_outputs(&mut self, b: &mut Budget<'_>) -> Result<()> {
        let declared = section(&self.template, "outputs")?;
        if declared.len() > OUTPUTS {
            return Err(invalid(format_args!(
                "The number of template outputs limit exceeded. Limit: {OUTPUTS} and actual: {}",
                declared.len()
            )));
        }
        let open = self.open.len();
        let site = Rc::new(Site::default());
        for (name, definition) in declared {
            let kind = Kind::named(own(&definition, "type")).ok_or_else(|| {
                invalid(format_args!(
                    "The template output '{name}' needs a supported type"
                ))
            })?;
            members(
                &definition,
                &format!("template output '{name}'"),
                &["type", "value", "condition", "copy", "metadata", "nullable"],
            )
            .map_err(invalid)?;
            let place = format!("the condition of the output '{name}'");
            let condition = self.known(b, place, own(&definition, "condition"), &site)?;
            if condition == Data::Boolean(false) {
                continue;
            }
            let value = match own(&definition, "copy") {
                repeat @ Data::Object(_) => self.output_loop(b, &name, repeat, &site),
                _ => self.evaluate(b, own(&definition, "value"), &site),
            };
            let value = value
                .and_then(|value| {
                    b.measure(&value)?;
                    Ok(value)
                })
                .map_err(|stop| language(stop, format_args!("the output '{name}'")))?;
            self.outputs.push(Output { name, kind, value });
        }
        if self.open.len() == open {
            self.results = Some(self.settled_outputs(b)?);
        }
        Ok(())
    }

    /// Complete the outputs with the state of the resources.
    pub fn settled_outputs(&mut self, b: &mut Budget<'_>) -> Result<Map<String, Value>> {
        let mut out = Map::new();
        for at in 0..self.outputs.len() {
            let Output { name, kind, value } = &self.outputs[at];
            let (name, kind, value) = (name.clone(), *kind, value.clone());
            let value = self
                .settled(b, &value)
                .and_then(|value| {
                    b.measure(&value)?;
                    Ok(value)
                })
                .map_err(|stop| language(stop, format_args!("the output '{name}'")))?;
            if value != Data::Null && !kind.accepts(&value) {
                return Err(fail(
                    400,
                    "InvalidTemplate",
                    format!(
                        "The template output '{name}' is not valid: The language expression evaluates to a value that is not of type '{}'.",
                        kind.name()
                    ),
                ));
            }
            out.insert(name, shown(kind, &value));
        }
        let out = Value::Object(out);
        if store::written(&out, false).len() > OUTPUT_BYTES {
            return Err(fail(
                400,
                "InvalidTemplate",
                format!(
                    "The template outputs exceed the simulator's {} KiB limit.",
                    OUTPUT_BYTES >> 10
                ),
            ));
        }
        match out {
            Value::Object(out) => Ok(out),
            _ => Err(internal()),
        }
    }

    /// The copy loop of an output. Its `copyIndex` needs no name.
    fn output_loop(
        &mut self,
        b: &mut Budget<'_>,
        name: &str,
        repeat: &Data,
        site: &Site,
    ) -> Outcome<Data> {
        members(repeat, "output copy loop", &["count", "input"]).map_err(invalid)?;
        let count = self.iterations(b, name, own(repeat, "count"), site)?;
        let input = own(repeat, "input");
        (0..count)
            .map(|i| {
                let mut inner = site.inside(name, i);
                inner.active = lower(name);
                self.evaluate(b, input, &inner.into())
            })
            .collect::<Outcome<_>>()
            .map(Data::array)
    }

    /// The parameters as answers show them.
    pub fn shown_parameters(&self) -> Map<String, Value> {
        self.parameters
            .values()
            .map(|p| (p.name.clone(), shown(p.kind, &p.value)))
            .collect()
    }

    /// The text of a deferred expression.
    pub fn deferred(&self, at: usize) -> &str {
        &self.open[at].text
    }
}

/// Write a body as the request for its provider.
fn encoded(b: &mut Budget<'_>, id: &str, body: &Data) -> Result<Vec<u8>> {
    b.measure(body)
        .map_err(|error| language(error, format_args!("the resource '{id}'")))?;
    let data = store::written(&values::value(body), true).into_bytes();
    if data.len() > REQUEST {
        return Err(fail(
            413,
            "RequestEntityTooLarge",
            format!(
                "The resource '{id}' exceeds the request limit of {} KiB.",
                REQUEST >> 10
            ),
        ));
    }
    Ok(data)
}
