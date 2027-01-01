//! The user pools of the emulator, which keeps the users, the clients, the codes and
//! the tokens. Tenka adds only the SAML sign-in that the emulator does not have.
use crate::{
    clock::Ctx,
    emulator::{ANSWER_LIMIT, Call, Emulator},
    failure::EmulatorFailure,
    form::Form,
    gate::Place,
};
use anyhow::{Result, anyhow, bail};
use http::Method;
use serde::{Deserialize, Deserializer, de::DeserializeOwned};
use serde_json::Value;
use std::{fmt, sync::Arc};

/// The region of everything that a browser reaches.
pub const REGION: &str = "us-east-1";
const MEDIA: &str = "application/x-amz-json-1.1";

/// An answer that the browser may see. Its text is fixed: it never holds values from
/// the request, the assertion or the emulator.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Refusal {
    pub status: u16,
    pub text: String,
}

impl fmt::Display for Refusal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.text)
    }
}

impl std::error::Error for Refusal {}

pub fn refusal(status: u16, text: impl Into<String>) -> anyhow::Error {
    let text = text.into();
    Refusal { status, text }.into()
}

pub fn refuse(text: impl Into<String>) -> anyhow::Error {
    refusal(400, text)
}

/// Names something of somebody else that the operator has to look at.
pub fn conflict(text: impl Into<String>) -> anyhow::Error {
    refusal(409, text)
}

/// Ends a wait for user pools that somebody has reserved. The request was never sent.
#[derive(Debug)]
pub struct PoolsReserved;

impl fmt::Display for PoolsReserved {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a sign-in still changes a user pool")
    }
}

impl std::error::Error for PoolsReserved {}

/// The code of an error that the emulator reported.
pub fn code(error: &anyhow::Error) -> &str {
    EmulatorFailure::of(error).map_or("", |failure| failure.code.as_str())
}

pub trait Pools {
    /// Performs one operation of Amazon Cognito.
    fn call(&self, ctx: &Ctx, operation: &str, input: Value) -> Result<Value>;
}

/// Reads the part of an answer with this name. An answer without it is empty.
pub fn part<T: DeserializeOwned>(mut answer: Value, name: &str) -> Result<T> {
    let found = if name.is_empty() {
        answer
    } else {
        answer.get_mut(name).map(Value::take).unwrap_or_default()
    };
    let found = if found.is_null() {
        Value::Object(serde_json::Map::default())
    } else {
        found
    };
    serde_json::from_value(found).map_err(|_| anyhow!("the user pools gave an unreadable answer"))
}

/// A null stands for a member without a value.
pub fn nullable<'de, D: Deserializer<'de>, T: Default + Deserialize<'de>>(
    from: D,
) -> Result<T, D::Error> {
    Ok(Option::deserialize(from)?.unwrap_or_default())
}

/// The pools for everybody. Each call waits while somebody has reserved them.
#[derive(Clone)]
pub struct Owner(pub Arc<Emulator>);

/// The pools for the one who keeps every other caller away. Its end lets them in.
pub struct Reserved {
    emulator: Arc<Emulator>,
    _place: Place,
}

impl Owner {
    pub fn reserve(&self, ctx: &Ctx) -> Result<Reserved> {
        let place = self.0.pools.write(ctx);
        Ok(Reserved {
            _place: place.map_err(|busy| anyhow::Error::from(busy).context(PoolsReserved))?,
            emulator: self.0.clone(),
        })
    }

    /// Runs one function. An error of the function is the second part of the answer.
    pub fn trigger(&self, ctx: &Ctx, function: &str, event: Vec<u8>) -> Result<(Vec<u8>, bool)> {
        // arn:aws:lambda:region:account:function:name[:qualifier]
        let parts: Vec<&str> = function.split(':').collect();
        let (name, qualifier) = match parts[..] {
            [_, _, "lambda", REGION, _, "function", name] => (name, None),
            [_, _, "lambda", REGION, _, "function", name, version] => (name, Some(version)),
            _ => bail!("a user pool trigger names no local function"),
        };
        let path = format!("/2015-03-31/functions/{name}/invocations");
        let query = qualifier.map_or_else(Form::default, |q| Form::of([("Qualifier", q)]));
        let call = Call::new(REGION, "lambda", Method::POST, &path)
            .header("content-type", "application/json")
            .query(query)
            .body(event);
        let sent = self.0.call_as(ctx, self.0.operator(), call);
        let reply = sent.map_err(|error| error.context("the AWS Emulator is unavailable"))?;
        if reply.status() != 200 {
            bail!(
                "a user pool trigger did not run: status {}",
                reply.status().as_u16()
            );
        }
        let failed = reply
            .headers()
            .get("x-amz-function-error")
            .is_some_and(|kind| !kind.is_empty());
        Ok((reply.into_body(), failed))
    }
}

fn send(emulator: &Emulator, ctx: &Ctx, operation: &str, input: &Value) -> Result<Value> {
    let target = format!("AWSCognitoIdentityProviderService.{operation}");
    emulator.json(ctx, REGION, "cognito-idp", MEDIA, &target, input)
}

impl Pools for Owner {
    fn call(&self, ctx: &Ctx, operation: &str, input: Value) -> Result<Value> {
        let place = self.0.pools.read(ctx);
        let _place = place.map_err(|busy| anyhow::Error::from(busy).context(PoolsReserved))?;
        send(&self.0, ctx, operation, &input)
    }
}

impl Pools for Reserved {
    fn call(&self, ctx: &Ctx, operation: &str, input: Value) -> Result<Value> {
        send(&self.emulator, ctx, operation, &input)
    }
}

impl Reserved {
    /// Sends a request to the sign-in page and reads its whole answer.
    pub fn page(&self, ctx: &Ctx, request: crate::Input) -> Result<crate::Reply> {
        let limit = ANSWER_LIMIT.min(crate::emulator::OBJECT_LIMIT);
        let sent = self.emulator.send(ctx, request, limit);
        sent.map_err(|error| error.context("the AWS Emulator's sign-in page is incomplete"))
    }

    pub fn host(&self) -> &str {
        &self.emulator.host
    }
}
