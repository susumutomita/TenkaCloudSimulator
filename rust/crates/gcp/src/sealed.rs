//! One request to a service with material: a key or a value that leaves the
//! state file when its time has come. What is due goes before every request.
use crate::front::{Result, exhausted, parameter};
use crate::material::{self, Material};
use crate::rest::Checked;
use crate::{PROJECT, message, moment};
use serde_json::{Map, Value};
use std::sync::{
    Mutex,
    atomic::{AtomicUsize, Ordering},
};
use tenka_sim_core::{Host, schema::Database};

pub struct Call<'a> {
    /// Held only within transact, because an RSA key takes long to make.
    pub state: &'a Mutex<Database>,
    pub host: &'a dyn Host,
    pub now: i128,
    pub call: &'a Checked<'a>,
    /// Destroys what has become due since the last request.
    pub settle: fn(&Material<'_>, &dyn Host) -> Result<()>,
}

impl Call<'_> {
    /// Runs work after what is due. That is a transaction of its own: a refusal
    /// must not bring material back.
    pub fn transact<T>(&self, work: impl FnOnce(&Material<'_>) -> Result<T>) -> Result<T> {
        let mut db = self
            .state
            .lock()
            .map_err(|_| "the state is not available")?;
        material::transact(&mut db, |m| (self.settle)(&m, self.host))?;
        material::transact(&mut db, |m| work(&m))
    }
    pub fn query(&self, name: &str) -> &str {
        parameter(&self.call.query, name)
    }
    pub fn micros(&self) -> i64 {
        micros(self.now)
    }
    pub fn decode(
        &self,
        name: &str,
        why: &str,
        fields: message::Fields,
    ) -> Result<Map<String, Value>> {
        Ok(message::decode(self.call.body, name, why, fields)?)
    }
}

pub fn micros(nanos: i128) -> i64 {
    nanos.div_euclid(1000) as i64
}
pub fn at(micros: i64) -> Value {
    moment::stamp(i128::from(micros) * 1000).into()
}

/// The API name of a resource.
pub fn full(name: &str) -> String {
    format!("projects/{PROJECT}/{name}")
}

pub fn text<'a>(message: &'a Map<String, Value>, member: &str) -> &'a str {
    message.get(member).and_then(Value::as_str).unwrap_or("")
}

/// The bytes of a message that decode has read.
pub fn bytes(message: &Map<String, Value>, member: &str) -> Vec<u8> {
    message::bytes(text(message, member)).unwrap_or_default()
}
pub fn padded(data: &[u8]) -> String {
    use base64::{Engine, engine::general_purpose::STANDARD};
    STANDARD.encode(data)
}

/// Whether the checksum that a caller may send is the one of data.
pub fn is_sum(given: Option<&Value>, data: &[u8]) -> bool {
    given.is_none_or(|sum| sum.as_i64() == Some(i64::from(message::crc32c(data))))
}

/// Lets one caller at a time make an RSA key, which takes a processor for
/// seconds, while a few wait.
pub struct Line {
    places: AtomicUsize,
    turn: Mutex<()>,
}

/// With the one whose turn it is.
const MOST_IN_LINE: usize = 5;

impl Line {
    pub const fn new() -> Self {
        Self {
            places: AtomicUsize::new(0),
            turn: Mutex::new(()),
        }
    }
    pub fn wait<T>(&self, work: impl FnOnce() -> Result<T>) -> Result<T> {
        struct Place<'a>(&'a AtomicUsize);
        impl Drop for Place<'_> {
            fn drop(&mut self) {
                self.0.fetch_sub(1, Ordering::AcqRel);
            }
        }
        let before = self.places.fetch_add(1, Ordering::AcqRel);
        let _place = Place(&self.places);
        if before >= MOST_IN_LINE {
            return Err(exhausted(format!(
                "The simulator makes one RSA key at a time, and {MOST_IN_LINE} requests wait for one. Try again."
            )));
        }
        let _turn = self.turn.lock().unwrap_or_else(|e| e.into_inner());
        work()
    }
}
impl Default for Line {
    fn default() -> Self {
        Self::new()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn line_refuses_the_sixth() {
        static LINE: Line = Line::new();
        LINE.places.store(MOST_IN_LINE, Ordering::Release); // others that wait
        assert!(LINE.wait(|| Ok(())).is_err());
        LINE.places.fetch_sub(1, Ordering::AcqRel);
        assert!(LINE.wait(|| Ok(())).is_ok());
        assert_eq!(LINE.places.load(Ordering::Acquire), MOST_IN_LINE - 1);
    }
}
