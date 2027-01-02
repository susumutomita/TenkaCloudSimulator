//! Creates, changes and deletes the function URL of a stack through the Lambda API of
//! the emulator. It only reaches functions of the stack. The ARN of the function with
//! its qualifier is the physical ID.
use super::{
    Channel,
    asks::{StackAction, about},
    read::given,
    request::{Attributes, CustomRequest},
    web_acl::INCOMPLETE,
};
use crate::{
    clock::Ctx,
    failure::unanswered,
    form::Form,
    provision::{Fault, new_fault},
};
use anyhow::{Context, Result, bail, ensure};
use http::Method;
use regex::Regex;
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::Value;
use std::sync::LazyLock;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const READS: &str = "GetFunctionUrlConfig";
const CREATES: &str = "CreateFunctionUrlConfig";
const UPDATES: &str = "UpdateFunctionUrlConfig";
const DELETES: &str = "DeleteFunctionUrlConfig";
const TARGET: &str = "TargetFunctionArn";
const PHYSICAL: &str = "PhysicalResourceId";

/// What CloudFormation accepts as TargetFunctionArn: a name, an ARN or a part of an ARN.
static FUNCTION: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("^(?:(?:arn:aws:lambda:([a-z0-9-]+):)?(?:([0-9]{12}):)?function:)?([a-zA-Z0-9_-]{1,64})(?::([a-zA-Z0-9_-]{1,128}))?$")
        .expect("the pattern is valid")
});

/// Names one function URL. The account is empty if the target does not name one.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
struct Address {
    account: String,
    name: String,
    qualifier: String,
}

impl Address {
    fn parse(region: &str, target: &str, qualifier: &str) -> Result<Self, Fault> {
        let parts = FUNCTION.captures(target);
        let part = |at: usize| {
            let found = parts.as_ref().and_then(|parts| parts.get(at));
            found.map_or("", |found| found.as_str())
        };
        let (place, own) = (part(1), part(4));
        if parts.is_none()
            || !place.is_empty() && place != region
            || !own.is_empty() && !qualifier.is_empty() && own != qualifier
        {
            let kind = "invalid TargetFunctionArn or Qualifier";
            return Err(new_fault(READS, TARGET, kind));
        }
        Ok(Self {
            account: part(2).into(),
            name: part(3).into(),
            qualifier: if own.is_empty() { qualifier } else { own }.into(),
        })
    }

    /// Whether the target means a function of another account than the one that was
    /// found by its name.
    fn elsewhere(&self, arn: &str) -> bool {
        !self.account.is_empty() && !arn.contains(&format!(":{}:function:", self.account))
    }
}

/// The body of the Lambda API.
#[derive(Clone, Debug, Default, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
struct Config {
    #[serde(deserialize_with = "given")]
    auth_type: String,
    #[serde(deserialize_with = "given")]
    invoke_mode: String,
    #[serde(deserialize_with = "given")]
    cors: Cors,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
struct Cors {
    #[serde(deserialize_with = "loose", skip_serializing_if = "Value::is_null")]
    allow_credentials: Value,
    #[serde(deserialize_with = "given", skip_serializing_if = "Vec::is_empty")]
    allow_headers: Vec<String>,
    #[serde(deserialize_with = "given", skip_serializing_if = "Vec::is_empty")]
    allow_methods: Vec<String>,
    #[serde(deserialize_with = "given", skip_serializing_if = "Vec::is_empty")]
    allow_origins: Vec<String>,
    #[serde(deserialize_with = "given", skip_serializing_if = "Vec::is_empty")]
    expose_headers: Vec<String>,
    #[serde(deserialize_with = "loose", skip_serializing_if = "Value::is_null")]
    max_age: Value,
}

/// A number or a boolean. CloudFormation gives a custom resource both as text.
fn loose<'de, D: Deserializer<'de>>(from: D) -> Result<Value, D::Error> {
    let value = Value::deserialize(from)?;
    let found = match &value {
        Value::Null | Value::Bool(_) => Some(value),
        Value::Number(number) => number.as_i64().map(Value::from),
        Value::String(text) => match text.as_str() {
            "true" => Some(true.into()),
            "false" => Some(false.into()),
            text => text.parse::<i64>().ok().map(Value::from),
        },
        _ => None,
    };
    found.ok_or_else(|| serde::de::Error::custom("neither a number nor a boolean"))
}

impl Config {
    /// The same without the settings that change nothing.
    fn plain(&self) -> Self {
        let mut plain = self.clone();
        if plain.cors.allow_credentials == false {
            plain.cors.allow_credentials = Value::Null;
        }
        if plain.cors.max_age == 0 {
            plain.cors.max_age = Value::Null;
        }
        plain
    }

    fn same(&self, other: &Self) -> bool {
        self.plain() == other.plain()
    }
}

/// A function URL that exists.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Present {
    function_url: String,
    function_arn: String,
    creation_time: String,
    #[serde(flatten)]
    config: Config,
}

impl Present {
    fn attributes(&self) -> Attributes {
        Attributes::from_iter([
            ("FunctionUrl".into(), self.function_url.as_str().into()),
            ("FunctionArn".into(), self.function_arn.as_str().into()),
        ])
    }

    /// Whether the URL is not older than a change of its stack.
    fn made_since(&self, start: OffsetDateTime) -> Result<bool, Fault> {
        OffsetDateTime::parse(&self.creation_time, &Rfc3339)
            .map(|created| created >= start)
            .map_err(|_| new_fault(READS, "CreationTime", INCOMPLETE))
    }
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Stated {
    target_function_arn: String,
    qualifier: String,
}

fn used(operation: &'static str) -> Fault {
    new_fault(operation, TARGET, "the function already has a function URL")
}

fn action(name: &'static str, arn: &str, auth: &str) -> StackAction {
    StackAction::new(name, arn).stating("lambda:functionurlauthtype", auth)
}

impl Channel {
    pub(super) fn function_url(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() {
            self.delete_url(ctx, region, request)?;
            return Ok(Attributes::new());
        }
        let (status, start) = self
            .asks(ctx, region, request)
            .map_err(|error| about(CREATES, "StackId", error))?;
        let invalid = || {
            let kind = "invalid properties of a function URL";
            new_fault(CREATES, "ResourceProperties", kind)
        };
        let stated: Option<Stated> = serde_json::from_str(&request.properties).ok();
        let wanted: Option<Config> = serde_json::from_str(&request.properties).ok();
        let (stated, mut wanted) = stated.zip(wanted).with_context(invalid)?;
        if wanted.invoke_mode.is_empty() {
            wanted.invoke_mode = "BUFFERED".into(); // An update must also undo another mode.
        }
        let (address, arn) = self.url_of_stack(
            ctx,
            region,
            &request.stack,
            &stated.target_function_arn,
            &stated.qualifier,
        )?;
        let Some(arn) = arn else {
            bail!(new_fault(CREATES, TARGET, "the function does not exist"));
        };
        if address.elsewhere(&arn) {
            let kind = "the function belongs to another account";
            bail!(new_fault(CREATES, TARGET, kind));
        }
        let mut exists = false;
        if request.updates() {
            self.unused_url(ctx, region, request, &arn)?;
            // The URL exists if only its settings change, or if CloudFormation goes back
            // to the function that it had before.
            if let Some(present) = self.present_url(ctx, region, &address)? {
                if request.physical != arn && status != "UPDATE_ROLLBACK_IN_PROGRESS" {
                    // An earlier delivery of this request can have made it. So can
                    // another new resource, but probably with other settings.
                    let made = present.made_since(start)? && present.config.same(&wanted);
                    ensure!(made, used(CREATES));
                }
                if present.function_arn == arn && present.config.same(&wanted) {
                    // The rollback of a refused change needs no permission.
                    *physical = arn;
                    return Ok(present.attributes());
                }
                exists = true;
            }
        }
        let (method, operation, name) = match exists {
            true => (Method::PUT, UPDATES, "lambda:UpdateFunctionUrlConfig"),
            false => (Method::POST, CREATES, "lambda:CreateFunctionUrlConfig"),
        };
        let needed = action(name, &arn, &wanted.auth_type);
        self.allow(ctx, region, request, TARGET, needed)?;
        let body = serde_json::to_vec(&wanted)?;
        let (data, code) = self
            .call_url(ctx, region, method, &address, Some(body))
            .map_err(|error| error.context(unanswered(operation, TARGET, 0)))?;
        match code {
            409 => bail!(used(operation)),
            200..300 => {}
            _ => bail!(unanswered(operation, TARGET, code)),
        }
        let created = serde_json::from_slice::<Present>(&data).ok();
        let whole = |one: &Present| !one.function_url.is_empty() && one.function_arn == arn;
        let created = created
            .filter(whole)
            .with_context(|| new_fault(operation, TARGET, INCOMPLETE))?;
        *physical = arn;
        Ok(created.attributes())
    }

    /// None if the function has no such URL.
    fn present_url(&self, ctx: &Ctx, region: &str, address: &Address) -> Result<Option<Present>> {
        let (data, code) = self
            .call_url(ctx, region, Method::GET, address, None)
            .map_err(|error| error.context(unanswered(READS, TARGET, 0)))?;
        match code {
            404 => return Ok(None),
            200 => {}
            _ => bail!(unanswered(READS, TARGET, code)),
        }
        let found = serde_json::from_slice::<Present>(&data).ok();
        let whole = |one: &Present| !one.function_url.is_empty() && !one.function_arn.is_empty();
        let found = found
            .filter(whole)
            .with_context(|| new_fault(READS, TARGET, INCOMPLETE))?;
        Ok(Some(found))
    }

    /// Finds a function of the stack and the ARN of its URL. There is no ARN if the
    /// function does not exist.
    fn url_of_stack(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        target: &str,
        qualifier: &str,
    ) -> Result<(Address, Option<String>)> {
        let address = Address::parse(region, target, qualifier)?;
        let function = self
            .stack_function(ctx, region, stack, &address.name)
            .with_context(|| {
                let kind = "the function cannot be read or does not belong to the stack";
                new_fault("GetFunction", TARGET, kind)
            })?;
        let arn = function.map(|function| function.arn);
        let arn = arn.filter(|arn| !arn.is_empty()).map(|arn| {
            if address.qualifier.is_empty() {
                arn
            } else {
                format!("{arn}:{}", address.qualifier)
            }
        });
        Ok((address, arn))
    }

    fn delete_url(&self, ctx: &Ctx, region: &str, request: &CustomRequest) -> Result<()> {
        let mut physical = request.physical.clone();
        if !physical.starts_with("arn:") {
            // The creation failed, or an update is undone: then the emulator sends a name
            // of its own, and only its events have the ARN.
            let created = self
                .created_url(ctx, region, request)
                .map_err(|error| about(DELETES, PHYSICAL, error))?;
            match created {
                Some(created) => physical = created,
                None => return Ok(()),
            }
        }
        let (address, arn) = self.url_of_stack(ctx, region, &request.stack, &physical, "")?;
        let Some(arn) = arn else {
            return Ok(()); // The URL ended with its function.
        };
        if arn != physical {
            let kind = "it is not the ARN of a function of the stack";
            bail!(new_fault(DELETES, PHYSICAL, kind));
        }
        self.asks(ctx, region, request)
            .map_err(|error| about(DELETES, "StackId", error))?;
        self.unused_url(ctx, region, request, &arn)?;
        let Some(present) = self.present_url(ctx, region, &address)? else {
            return Ok(());
        };
        let name = "lambda:DeleteFunctionUrlConfig";
        let needed = action(name, &arn, &present.config.auth_type);
        self.allow(ctx, region, request, PHYSICAL, needed)?;
        let (_, code) = self
            .call_url(ctx, region, Method::DELETE, &address, None)
            .map_err(|error| error.context(unanswered(DELETES, PHYSICAL, 0)))?;
        let gone = code / 100 == 2 || code == 404;
        ensure!(gone, unanswered(DELETES, PHYSICAL, code));
        Ok(())
    }

    /// The ARN of the URL that a stack created for a resource since its caller's last
    /// change began.
    fn created_url(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
    ) -> Result<Option<String>> {
        let (arn, complete) = self.created_arn(ctx, region, request)?;
        if complete || !arn.is_empty() {
            return Ok(Some(arn).filter(|arn| !arn.is_empty()));
        }
        // The emulator has dropped events of the change. A function has one URL for each
        // qualifier, and nobody but the stack creates the URL of its resource while it
        // changes.
        let Ok(stated) = serde_json::from_str::<Stated>(&request.properties) else {
            return Ok(None); // The creation was refused.
        };
        let (target, qualifier) = (&stated.target_function_arn, &stated.qualifier);
        if Address::parse(region, target, qualifier).is_err() {
            return Ok(None);
        }
        let found = self.url_of_stack(ctx, region, &request.stack, target, qualifier)?;
        let (address, Some(arn)) = found else {
            return Ok(None);
        };
        if address.elsewhere(&arn) {
            return Ok(None);
        }
        let Some(present) = self.present_url(ctx, region, &address)? else {
            return Ok(None);
        };
        let last = self.last_change(ctx, region, &request.stack)?;
        Ok(present.made_since(last.start())?.then_some(arn))
    }

    /// Refuses a function URL that another resource of the stack has.
    fn unused_url(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        arn: &str,
    ) -> Result<()> {
        let taken = "the function URL belongs to another resource of the stack";
        self.unused(ctx, region, request, arn, new_fault(READS, TARGET, taken))
    }

    fn call_url(
        &self,
        ctx: &Ctx,
        region: &str,
        method: Method,
        address: &Address,
        body: Option<Vec<u8>>,
    ) -> Result<(Vec<u8>, u16)> {
        let mut query = Form::default();
        if !address.qualifier.is_empty() {
            query.set("Qualifier", &address.qualifier);
        }
        let path = format!("/2021-10-31/functions/{}/url", address.name);
        let answer = self
            .emulator
            .rest(ctx, region, "lambda", method, &path, query, body)?;
        if let Some(names) = &self.names {
            names.function_urls(&answer.0);
        }
        Ok(answer)
    }
}

#[test]
fn a_target_names_one_function() {
    let parse = |target, qualifier| Address::parse("us-east-1", target, qualifier);
    let whole = "arn:aws:lambda:us-east-1:123456789012:function:one:live";
    let address = parse(whole, "").unwrap();
    assert_eq!(
        (address.name.as_str(), &*address.qualifier),
        ("one", "live")
    );
    assert!(address.elsewhere("arn:aws:lambda:us-east-1:210987654321:function:one:live"));
    assert_eq!(parse("one", "live").unwrap().qualifier, "live");
    for (target, qualifier) in [
        ("arn:aws:lambda:eu-west-1:123456789012:function:one", ""),
        ("one:live", "test"),
        ("one/two", ""),
    ] {
        assert!(parse(target, qualifier).is_err(), "{target}");
    }
    let config = |text: &str| serde_json::from_str::<Config>(text).unwrap();
    let stated =
        config(r#"{"AuthType": "NONE", "Cors": {"MaxAge": "0", "AllowCredentials": "false"}}"#);
    assert!(stated.same(&config(r#"{"AuthType": "NONE"}"#)));
    let sent = serde_json::to_string(&stated).unwrap();
    assert!(
        sent.contains(r#""Cors":{"AllowCredentials":false,"MaxAge":0}"#),
        "{sent}"
    );
}
