//! Controls with which the operator of this process supplies what AWS takes
//! from people, devices or hardware. None is an AWS API, so none has an SDK
//! operation or an IAM action. The host admits only the operator.
pub use crate::operator::quote;
use crate::{
    attach::Platform,
    generate::Entropy,
    operator::{Refusal, refusal},
    raw::{self, Raw},
    references::Error,
    route::Index,
    store,
    value::Failure,
};
use http::StatusCode;
use rusqlite::Connection;
use serde_json::value::RawValue;
use std::collections::BTreeMap;
use time::OffsetDateTime;

pub struct Control {
    pub path: &'static str,
    /// The largest body in bytes.
    pub limit: usize,
    /// The members of the one JSON object that it takes, for a refusal.
    pub example: &'static str,
    pub serve: fn(&mut Desk<'_>, &Body<'_>) -> Result<Vec<u8>, Stop>,
}

/// What a service kept in this process in place of sending it, which only the
/// operator may read at `<prefix><region>/<last>`.
pub struct Sink {
    pub prefix: &'static str,
    pub last: &'static str,
    pub serve: fn(&mut Desk<'_>, region: &str) -> Result<Vec<u8>, Stop>,
}
impl Sink {
    /// The Region of a path below the prefix. None when nothing is there.
    pub fn region<'a>(&self, path: &'a str, regions: &[&str]) -> Option<&'a str> {
        let (region, last) = path.strip_prefix(self.prefix)?.split_once('/')?;
        (last == self.last && regions.contains(&region)).then_some(region)
    }
}

/// What a control works with.
pub struct Desk<'a> {
    pub db: &'a Connection,
    pub account: &'a str,
    pub regions: &'a [String],
    pub services: &'a Index,
    pub now: OffsetDateTime,
    pub entropy: &'a mut dyn Entropy,
    pub platform: &'a dyn Platform,
}

pub enum Stop {
    Refused(Refusal),
    /// The state of this process failed. The caller learns nothing more.
    Internal,
}

pub fn refused(status: StatusCode, message: impl Into<String>) -> Stop {
    Stop::Refused(Refusal {
        status,
        message: message.into(),
    })
}

impl From<Error> for Stop {
    fn from(error: Error) -> Self {
        match error {
            Error::Modeled(failure) if failure.fault.kind == "internal" => Self::Internal,
            error => refusal(error).map_or(Self::Internal, Self::Refused),
        }
    }
}
impl From<Failure> for Stop {
    fn from(failure: Failure) -> Self {
        Error::from(failure).into()
    }
}
impl From<store::Error> for Stop {
    fn from(error: store::Error) -> Self {
        Error::from(error).into()
    }
}
impl From<rusqlite::Error> for Stop {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}

impl Desk<'_> {
    /// Refuse a Region that this process does not serve.
    pub fn serves(&self, region: &str) -> Result<(), Stop> {
        if self.regions.iter().any(|served| served == region) {
            return Ok(());
        }
        Err(refused(
            StatusCode::BAD_REQUEST,
            format!("Region {} is not served.", quote(region)),
        ))
    }

    /// The clock of stored times, which have milliseconds.
    pub fn clock(&self) -> OffsetDateTime {
        crate::rds::clock(self.now)
    }

    /// A new identifier of a declared format such as `uuid`.
    pub fn issue(&mut self, format: &str) -> Result<String, Stop> {
        crate::generate::Generator::parse(format)
            .and_then(|generator| generator.issue("", self.entropy))
            .map_err(|_| Stop::Internal)
    }
}

/// The body of a request to a control.
pub struct Body<'a> {
    pub data: &'a [u8],
    pub example: &'static str,
}

impl Body<'_> {
    /// The one JSON value of the body. None from `parse` means that it does
    /// not have the members of the example.
    pub fn read<T>(&self, parse: impl FnOnce(&Raw) -> Option<T>) -> Result<T, Stop> {
        let data = raw::normalize(self.data);
        let mut values = serde_json::Deserializer::from_slice(&data).into_iter::<&RawValue>();
        let input = match values.next() {
            Some(Ok(first)) => raw::read(first, 0).ok().and_then(|value| parse(&value)),
            _ => None,
        };
        let input = input
            .ok_or_else(|| refused(StatusCode::BAD_REQUEST, format!("Send {}.", self.example)))?;
        let rest = &data[values.byte_offset()..];
        if rest.iter().any(|byte| !b" \t\r\n".contains(byte)) {
            return Err(refused(
                StatusCode::BAD_REQUEST,
                "Send exactly one JSON object.",
            ));
        }
        Ok(input)
    }
}

/// The members of an object that may have only these names. As in the
/// reference, the case of a name does not matter and null counts as absent.
pub fn members<'a>(
    value: &'a Raw,
    names: &[&'static str],
) -> Option<BTreeMap<&'static str, &'a Raw>> {
    let fields = match value {
        Raw::Object(fields) => fields,
        Raw::Null => return Some(BTreeMap::new()),
        _ => return None,
    };
    let mut found = BTreeMap::new();
    for (key, value) in fields {
        let name = names
            .iter()
            .find(|name| *name == key)
            .or_else(|| names.iter().find(|name| name.eq_ignore_ascii_case(key)))?;
        if !matches!(value, Raw::Null) {
            found.insert(*name, value);
        }
    }
    Some(found)
}

/// A text member. None for another type, and empty when it is absent.
pub fn text(value: Option<&&Raw>) -> Option<String> {
    match value {
        None => Some(String::new()),
        Some(Raw::String(text)) => Some(text.clone()),
        Some(_) => None,
    }
}

/// A whole number member. None for another type, and 0 when it is absent.
pub fn whole(value: Option<&&Raw>) -> Option<i64> {
    match value {
        None => Some(0),
        Some(Raw::Number(number)) => number.parse().ok(),
        Some(_) => None,
    }
}

/// A list member. None for another type, and empty when it is absent.
pub fn list<'a>(value: Option<&&'a Raw>) -> Option<&'a [Raw]> {
    match value {
        None => Some(&[]),
        Some(Raw::Array(items)) => Some(items),
        Some(_) => None,
    }
}

/// The answer of a control, as one line of JSON.
pub fn answer(value: &impl serde::Serialize) -> Result<Vec<u8>, Stop> {
    let text = serde_json::to_string(value).map_err(|_| Stop::Internal)?;
    let mut data = raw::escape(&text).into_bytes();
    data.push(b'\n');
    Ok(data)
}

/// Serve a control to its operator.
pub fn serve(control: &Control, desk: &mut Desk<'_>, body: &[u8]) -> Result<Vec<u8>, Stop> {
    if body.len() > control.limit {
        return Err(refused(
            StatusCode::BAD_REQUEST,
            format!("The request body must be at most {} bytes.", control.limit),
        ));
    }
    let body = Body {
        data: body,
        example: control.example,
    };
    (control.serve)(desk, &body)
}
