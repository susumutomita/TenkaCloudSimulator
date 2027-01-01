//! Functions of one service, attached to the sites that its generated
//! declaration names. An operation is served only when every site that it
//! uses has its function, so a missing one is a refusal and never a success
//! without the check.
use crate::{
    Service,
    authorize::Checks,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::Row,
    value::{Canonical, Failure},
};
use anyhow::{Context as _, ensure};
use rusqlite::Transaction;
use serde_json::Value;
use std::collections::BTreeMap;
use time::OffsetDateTime;

pub type Input = BTreeMap<String, Canonical>;
pub type Checked = std::result::Result<(), Failure>;

#[derive(Clone, Copy)]
pub enum Hook {
    /// The whole operation after its check and the roles it passes.
    Handle(fn(&mut Lookup<'_, '_, '_, '_>, &Input, &mut Projection<'_, '_>) -> Result<Fields>),
    /// The request before any read. It may complete or drop members.
    Check(fn(&mut Fields) -> Checked),
    /// The same, with the code that the service gives its refusals.
    Listed(
        fn(&mut Fields) -> std::result::Result<(), Fault>,
        Option<&'static str>,
    ),
    /// The same, for a check that needs the clock of the request.
    Timed(fn(&mut Fields, OffsetDateTime) -> Checked),
    /// The request before the roles it passes, with the database at hand.
    Preflight(fn(&mut Lookup<'_, '_, '_, '_>) -> Result<()>),
    /// The found row and its parent, after authorization.
    Guard(fn(&mut Lookup<'_, '_, '_, '_>, &Row, Option<&Row>) -> Result<()>),
    /// The document before the request and the one with its members.
    Patch(fn(&Fields, &mut Fields) -> Checked),
    /// The changed document and the members of the request.
    Merged(fn(&mut Fields, &Fields) -> Checked),
    /// The stored document and the one that replaces it.
    Replacement(fn(&Fields, &Fields) -> Checked),
    /// The stored row and the one that replaces it, in the transaction.
    Update(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &Row, &Row) -> Result<()>),
    /// The row in the transaction that inserts, changes or removes it.
    Stored(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &mut Row) -> Result<()>),
    /// The row that refers and the one it refers to.
    Reference(fn(&Row, &Row) -> Checked),
    /// Whether a list keeps this document.
    Keep(fn(&Input, &Fields) -> bool),
    /// The ARN to ask IAM about in place of the row's own.
    Target(fn(&Checks<'_>, &str) -> String),
    /// Every ARN to ask IAM about.
    Targets(fn(&Checks<'_>) -> Vec<String>),
    /// The document as it is at this time.
    At(fn(&mut Fields, OffsetDateTime)),
    /// The document of a new row, or of a reply.
    Document(fn(&mut Fields)),
    /// Whether a row that is still stored is over for its callers.
    Gone(fn(&mut Lookup<'_, '_, '_, '_>, &Row) -> Result<bool>),
}

/// A generated site such as `polly.PutLexicon.handle`. A bare
/// `bedrock.GetFoundationModel` names an operation that the reference serves
/// by a function of its own without declaring one. With `Stored` it names a
/// creation that the reference completes outside its declaration.
pub type Attachment = (&'static str, Hook);

fn fits(hook: Hook, key: &str) -> bool {
    match hook {
        Hook::Handle(_) => key == "handle",
        Hook::Check(_) | Hook::Listed(..) | Hook::Timed(_) => key == "check",
        Hook::Preflight(_) => key == "preflight",
        Hook::Guard(_) => key == "guard",
        Hook::Patch(_) => key == "patch",
        Hook::Merged(_) => key == "merged",
        Hook::Replacement(_) => key == "checkReplacement",
        Hook::Update(_) => key == "checkUpdate",
        Hook::Stored(_) => matches!(key, "checkCreate" | "checkDelete" | "checkInUse" | "record"),
        Hook::Reference(_) => key == "checkRef",
        Hook::Keep(_) => key == "keep",
        Hook::Target(_) => key == "authorizeResource",
        Hook::Targets(_) => key == "authorizeEach",
        Hook::At(_) => key == "at",
        Hook::Document(_) => matches!(key, "initDocument" | "projectResponse"),
        Hook::Gone(_) => key == "gone",
    }
}

impl Service {
    /// Refuse a name that the declaration does not have, so a renamed or
    /// mistyped site stops the program at its start.
    pub fn attach(mut self, hooks: &[Attachment]) -> anyhow::Result<Self> {
        let model = self.definition().model.clone();
        for &(site, hook) in hooks {
            let (owner, key) = site
                .rsplit_once('.')
                .context("a site without its service")?;
            let own = owner == model
                && self.declares(key)
                && matches!(hook, Hook::Handle(_) | Hook::Stored(_));
            ensure!(
                own || (self.is_site(site) && fits(hook, key)),
                "{model} has no function site {site} of this kind"
            );
            ensure!(
                self.attached.insert(site, hook).is_none(),
                "two functions for {site}"
            );
        }
        self.settle();
        Ok(self)
    }

    pub(crate) fn attached(&self, spec: &Value, key: &str) -> Option<Hook> {
        self.attached.get(spec[key].as_str()?).copied()
    }

    /// Run the attached check of the operation. False when it has none.
    pub(crate) fn checked(
        &self,
        spec: &Value,
        fields: &mut Fields,
        now: OffsetDateTime,
    ) -> std::result::Result<bool, Failure> {
        match self.attached(spec, "Check") {
            Some(Hook::Check(check)) => check(fields)?,
            Some(Hook::Timed(check)) => check(fields, now)?,
            Some(Hook::Listed(check, code)) => check(fields).map_err(|fault| Failure {
                fault,
                code: code.map(String::from),
                fields: Fields::new(),
            })?,
            _ => return Ok(false),
        }
        Ok(true)
    }

    /// The function that serves the whole operation, if it has one.
    pub(crate) fn handler(&self, name: &str, spec: &Value) -> Option<Hook> {
        self.whole(name).or_else(|| self.attached(spec, "Handle"))
    }

    /// The function that serves the operation in place of everything that its
    /// declaration names.
    pub(crate) fn whole(&self, name: &str) -> Option<Hook> {
        if self.attached.is_empty() {
            return None;
        }
        self.bare(name)
            .filter(|hook| matches!(hook, Hook::Handle(_)))
    }

    /// The function that completes a new row in the transaction that inserts it.
    pub(crate) fn completion(&self, name: &str) -> Option<Hook> {
        self.bare(name)
            .filter(|hook| matches!(hook, Hook::Stored(_)))
    }

    fn bare(&self, name: &str) -> Option<Hook> {
        let own = format!("{}.{name}", self.definition().model);
        self.attached.get(own.as_str()).copied()
    }
}

/// The functions of the services that live in this crate.
pub(crate) fn own(model: &str) -> Vec<Attachment> {
    let mut hooks = crate::checks::attached(model);
    match model {
        "bedrock" => hooks.extend_from_slice(crate::bedrock::HOOKS),
        "personalize" => hooks.extend_from_slice(crate::personalize::HOOKS),
        "redshift" => hooks.extend(
            crate::redshift::CHECKS
                .iter()
                .map(|&(site, check)| (site, Hook::Check(check))),
        ),
        "sagemaker" => hooks.extend_from_slice(crate::checks::sagemaker_config::HOOKS),
        "redshift-serverless" => hooks.extend_from_slice(crate::redshift::serverless::HOOKS),
        _ => {}
    }
    hooks
}

/// What the other services of the same process answer to a catalog service.
/// Each default is the answer of a process that does not have that service.
pub trait Platform {
    /// The execution role, target role and policy of a budget proposal, as
    /// the identifiers of their current generations.
    fn budget_targets(
        &self,
        _: &Transaction<'_>,
        _execution: &str,
        _role: &str,
        _policy: &str,
    ) -> std::result::Result<[String; 3], Failure> {
        Err(refuse(
            "InvalidParameterException",
            "The local IAM proposal target resolver is unavailable.",
        ))
    }

    /// An object of a local bucket of the Region, or none when it does not
    /// exist or is larger than the limit.
    fn object(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _bucket: &str,
        _key: &str,
        _limit: i64,
    ) -> std::result::Result<Option<Vec<u8>>, Failure> {
        Ok(None)
    }

    /// Why the local CloudFormation engine refuses a template.
    fn template(&self, _body: &str) -> std::result::Result<(), String> {
        Err("This provider has no local CloudFormation engine to validate templates.".into())
    }
}
/// A process with the catalog alone.
pub struct Alone;
impl Platform for Alone {}

/// What a function on plain JSON works with. Times are RFC 3339 text.
pub struct Plain<'a, 'd> {
    pub tx: &'a Transaction<'d>,
    pub operation: &'a str,
    pub input: &'a Value,
    pub region: &'a str,
    pub account: &'a str,
    pub principal: &'a str,
    pub now: &'a str,
    pub allow: &'a dyn Fn(&str, &str) -> bool,
    /// Random bytes for identifiers. False when the host has none.
    pub random: &'a dyn Fn(&mut [u8]) -> bool,
    pub platform: &'a dyn Platform,
    pub operator: &'a Operator,
}

/// Run a function on plain JSON in the transaction of its request. `failure`
/// gives the service's own refusal, or nothing when IAM denied the request.
pub fn plainly<E>(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    run: impl FnOnce(&Plain<'_, '_>) -> std::result::Result<Value, E>,
    failure: impl FnOnce(E) -> Option<Failure>,
) -> Result<Fields> {
    let stored = Canonical::Object(input.clone())
        .stored()
        .map_err(Failure::from)?;
    let Raw::Object(stored) = stored else {
        return Err(crate::authorize::internal().into());
    };
    let value = plain(&stored)?;
    let now = crate::value::stamp::format(q.env.now);
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let denied = std::cell::RefCell::new(None);
    let platform = q.rds.platform.unwrap_or(&Alone);
    let operator = q.rds.operator.unwrap_or_else(|| Operator::none());
    let result = {
        let auth = std::cell::RefCell::new(&mut *q.auth);
        let entropy = std::cell::RefCell::new(&mut *q.env.entropy);
        run(&Plain {
            tx: &tx,
            operation: q.call.name,
            input: &value,
            region: &q.call.region,
            account: q.env.account,
            principal: q.call.principal,
            now: &now,
            allow: &|action, resource| match auth.borrow_mut().action(action, resource) {
                Ok(()) => true,
                Err(refusal) => {
                    denied.replace(Some(refusal));
                    false
                }
            },
            random: &|bytes| entropy.borrow_mut().fill(bytes).is_ok(),
            platform,
            operator,
        })
    };
    match result {
        Ok(value) => {
            crate::mutation::commit(q.call.request, tx)?;
            reply(q, &value)
        }
        Err(error) => Err(failure(error)
            .or_else(|| denied.into_inner())
            .unwrap_or_else(crate::authorize::internal)
            .into()),
    }
}

/// What the operator of this process gave.
pub fn operator<'a>(q: &Lookup<'a, '_, '_, '_>) -> &'a Operator {
    q.rds.operator.unwrap_or_else(|| Operator::none())
}

/// A new identifier of a declared format such as `hex:32`.
pub fn issue(q: &mut Lookup<'_, '_, '_, '_>, format: &str) -> Result<String> {
    crate::generate::Generator::parse(format)
        .and_then(|generator| generator.issue("", q.env.entropy))
        .map_err(|_| crate::store::Error::Invalid("identifier format").into())
}

/// What the operator of this process gives to the services.
#[derive(Clone, Default)]
pub struct Operator {
    /// The model IDs that the operator maps to a local model.
    pub bedrock_models: Vec<String>,
    /// The checked contents of operator files, by the option that names them.
    pub files: BTreeMap<&'static str, Vec<u8>>,
    /// Signs the page tokens of this process.
    pub key: [u8; 32],
}
impl Operator {
    /// A process without any option.
    pub(crate) fn none() -> &'static Self {
        static NONE: std::sync::LazyLock<Operator> = std::sync::LazyLock::new(Operator::default);
        &NONE
    }
}

/// The declaration of one kind of the service.
pub fn resource<'a>(q: &Lookup<'a, '_, '_, '_>, kind: &str) -> Result<&'a Value> {
    q.call
        .service
        .definition()
        .resources
        .iter()
        .find(|resource| resource["Kind"] == kind)
        .ok_or_else(|| crate::store::Error::Invalid("unbound resource").into())
}

/// The ARN that a resource of this kind and name has, or would have.
pub fn arn(q: &Lookup<'_, '_, '_, '_>, kind: &str, name: &str) -> Result<String> {
    let pattern = resource(q, kind)?["ARN"].as_str().unwrap_or_default();
    let row = Row {
        id: name.into(),
        name: name.into(),
        ..Row::default()
    };
    Ok(q.env.arn(pattern, &row, None, q.input))
}

/// The tags of a request, from the member that holds them.
pub fn requested_tags(q: &Lookup<'_, '_, '_, '_>, member: &str) -> BTreeMap<String, String> {
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|op| op.input.as_ref())
        .and_then(|shape| model.shapes.get(shape))
        .and_then(|shape| shape.members.get(member));
    match (q.input.get(member), shape) {
        (Some(raw), Some(shape)) => crate::tags::tags_from(model, &shape.shape, raw),
        _ => BTreeMap::new(),
    }
}

/// The reply of a function that builds plain JSON, in the official shape.
/// Null stands for a reply without members.
pub fn reply(q: &Lookup<'_, '_, '_, '_>, value: &Value) -> Result<Fields> {
    let internal = crate::authorize::internal;
    let model = q.call.service.model();
    let fields = if value.is_null() {
        Fields::new()
    } else {
        let data = serde_json::to_vec(value).map_err(|_| internal())?;
        crate::raw::json_object(&data).map_err(|_| internal())?
    };
    let Some(shape) = model
        .operations
        .get(q.call.name)
        .and_then(|op| op.output.as_deref())
        .filter(|shape| !shape.is_empty())
    else {
        return Ok(Fields::new());
    };
    match crate::value::project(model, shape, &Raw::Object(fields), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}

/// The stored members of a request as plain JSON.
pub fn plain(fields: &Fields) -> Result<Value> {
    let data = crate::raw::encode(&Raw::Object(fields.clone())).map_err(Failure::from)?;
    serde_json::from_slice(&data).map_err(|_| Error::from(crate::authorize::internal()))
}

pub fn text<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(text)) => text,
        _ => "",
    }
}

pub fn refuse(code: &str, message: impl Into<String>) -> Failure {
    fault("invalid", code, message)
}

/// A refusal of a kind that the protocols map to a status: `notfound`,
/// `conflict`, `limit`, `unsupported`, `token`. An empty code stands for the
/// one that the service gives this kind.
pub fn fault(kind: &str, code: &str, message: impl Into<String>) -> Failure {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: message.into(),
        },
        code: (!code.is_empty()).then(|| code.into()),
        fields: Fields::new(),
    }
}

pub fn missing(message: impl Into<String>) -> Failure {
    Fault {
        kind: "notfound".into(),
        message: message.into(),
    }
    .into()
}
