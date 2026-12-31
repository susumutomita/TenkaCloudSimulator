//! Local Connect practice. The ingress supplies authenticated actor fields
//! and validates the JSON media type using the shared HTTP parser.
#[path = "connect_practice/stock.rs"]
pub mod stock;
use http::Request;
use regex::Regex;
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::sync::LazyLock;
use tenka_sim_rules::policy::ADMINISTRATOR;

pub struct Actor<'a> {
    pub operator: bool,
    pub authenticated: &'a str,
    pub selected: &'a str,
    pub temporary: bool,
    pub scoped: bool,
}
#[derive(Debug, PartialEq)]
pub enum Error {
    Denied,
    Invalid,
    Missing,
    Conflict,
    Fixture,
    Cancelled,
    Internal,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
type Result<T> = std::result::Result<T, Error>;
type Http = Request<Vec<u8>>;
impl Actor<'_> {
    fn check(&self, r: &Http) -> Result<()> {
        if !self.operator
            || self.authenticated != ADMINISTRATOR
            || self.selected != self.authenticated
            || self.temporary
            || self.scoped
            || r.headers().contains_key("authorization")
            || r.headers().contains_key("x-amz-security-token")
            || r.headers().get_all("x-simulator-principal").iter().count() > 1
        {
            return Err(Error::Denied);
        }
        if r.uri().query().is_some() {
            return Err(Error::Missing);
        }
        Ok(())
    }
}
fn version(v: &str) -> bool {
    (1..=128).contains(&v.len())
        && v.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
}
fn fields<T: serde::de::DeserializeOwned>(r: &Http) -> Result<T> {
    if r.headers().contains_key("content-encoding")
        || r.body().len() > 1024
        || r.headers().get_all("content-type").iter().count() != 1
        || !r.headers()["content-type"]
            .to_str()
            .ok()
            .is_some_and(|value| {
                let (media, params) = value.split_once(';').unwrap_or((value, ""));
                // Use the existing AWS MIME parameter parser after checking
                // this route's own media type. No request headers are changed.
                media.trim().eq_ignore_ascii_case("application/json")
                    && tenka_sim_rules::logs::media_type(&format!(
                        "application/x-amz-json-1.1;{params}"
                    ))
            })
        || r.body().iter().find(|b| !b.is_ascii_whitespace()) != Some(&b'{')
    {
        return Err(Error::Invalid);
    }
    serde_json::from_slice(r.body()).map_err(|_| Error::Invalid)
}
fn empty(r: &Http) -> Result<()> {
    if r.headers().contains_key("content-encoding") || !r.body().is_empty() {
        return Err(Error::Invalid);
    }
    Ok(())
}
#[derive(Debug, Deserialize, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct Update {
    pub action: String,
    pub revision: String,
}
#[derive(Debug, PartialEq)]
pub enum Decision {
    ListInstances,
    ListInsights(String),
    UpdateInsight(String, String, Update),
}
pub fn decision(actor: &Actor<'_>, r: &Http) -> Result<(String, Decision)> {
    static PATH: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^/_simulator/v1/connect-decisions/([a-z0-9-]{1,64})/instances(?:/([a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12})/insights(?:/([a-zA-Z0-9_-]{1,64}))?)?$").unwrap()
    });
    actor.check(r)?;
    let m = PATH.captures(r.uri().path()).ok_or(Error::Missing)?;
    let operation = match (r.method().as_str(), m.get(2), m.get(3)) {
        ("GET", None, None) => {
            empty(r)?;
            Decision::ListInstances
        }
        ("GET", Some(id), None) => {
            empty(r)?;
            Decision::ListInsights(id.as_str().into())
        }
        ("POST", Some(id), Some(sku)) => {
            let update: Update = fields(r)?;
            if !version(&update.revision)
                || !matches!(update.action.as_str(), "Accept" | "ActionTaken")
            {
                return Err(Error::Invalid);
            }
            Decision::UpdateInsight(id.as_str().into(), sku.as_str().into(), update)
        }
        _ => return Err(Error::Missing),
    };
    Ok((m[1].into(), operation))
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Start {
    fixture: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct End {
    revision: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Record {
    visitor: String,
    action: String,
    revision: String,
    slot: String,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Interaction {
    visitor: String,
    action: String,
    previous_slot: String,
    slot: String,
    outcome: String,
}
impl Record {
    fn validate(&self) -> Result<usize> {
        if !version(&self.revision) {
            return Err(Error::Invalid);
        }
        match (self.action.as_str(), self.slot.as_str()) {
            ("Lookup" | "RequestInterpreter" | "Cancel", "none")
            | ("Book" | "Reschedule", "09:00" | "10:00" | "11:00") => (),
            _ => return Err(Error::Invalid),
        }
        match self.visitor.as_str() {
            "Visitor1" => Ok(0),
            "Visitor2" => Ok(1),
            _ => Err(Error::Invalid),
        }
    }
    fn apply(self, slots: &mut [String; 2], i: usize) -> Result<Interaction> {
        let current = &slots[i];
        let (next, outcome) = match self.action.as_str() {
            "Lookup" => (
                current.clone(),
                if current == "none" {
                    "NotBooked"
                } else {
                    "Found"
                },
            ),
            "RequestInterpreter" => (current.clone(), "NeedsStaff"),
            "Book" | "Reschedule" => {
                let booking = self.action == "Book";
                if booking != (current == "none")
                    || current == &self.slot
                    || slots[1 - i] == self.slot
                {
                    return Err(Error::Conflict);
                }
                (self.slot, if booking { "Booked" } else { "Rescheduled" })
            }
            "Cancel" if current != "none" => (self.slot, "Cancelled"),
            _ => return Err(Error::Conflict),
        };
        Ok(Interaction {
            visitor: self.visitor,
            action: self.action,
            previous_slot: std::mem::replace(&mut slots[i], next.clone()),
            slot: next,
            outcome: outcome.into(),
        })
    }
}
enum Operation {
    List,
    Start,
    Get,
    End(End),
    Record(Record, usize),
}
fn operation(r: &Http, domain: bool, suffix: Option<&str>) -> Result<Operation> {
    match (r.method().as_str(), domain, suffix) {
        ("GET", _, None) => {
            empty(r)?;
            Ok(if domain {
                Operation::Get
            } else {
                Operation::List
            })
        }
        ("POST", true, None) if fields::<Start>(r)?.fixture == "TrainingDay" => {
            Ok(Operation::Start)
        }
        ("POST", true, Some("end")) => {
            let end: End = fields(r)?;
            if !version(&end.revision) {
                return Err(Error::Invalid);
            }
            Ok(Operation::End(end))
        }
        ("POST", true, Some("interactions")) => {
            let rec: Record = fields(r)?;
            let i = rec.validate()?;
            Ok(Operation::Record(rec, i))
        }
        ("POST", true, None) => Err(Error::Invalid),
        _ => Err(Error::Missing),
    }
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(Error::Conflict) }
}
pub fn appointments(
    db: &mut Connection,
    cancelled: impl FnOnce() -> bool,
    actor: &Actor<'_>,
    r: &Http,
    fresh: impl FnOnce() -> Result<String>,
) -> Result<(u16, Value)> {
    static PATH: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^/_simulator/v1/connect-health-appointments/([a-z0-9-]{1,64})/domains(?:/(dom-[a-z0-9]{17})/practice(?:/(interactions|end))?)?$").unwrap()
    });
    actor.check(r)?;
    let m = PATH.captures(r.uri().path()).ok_or(Error::Missing)?;
    let region = &m[1];
    let op = operation(r, m.get(2).is_some(), m.get(3).map(|s| s.as_str()))?;
    if !matches!(region, "us-east-1" | "us-west-2") {
        return Err(Error::Invalid);
    }
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    if matches!(op, Operation::List) {
        let domains=tx.prepare("SELECT d.id,d.name,p.domain IS NOT NULL FROM aws_catalog_resources d LEFT JOIN aws_health_appointment_practice p ON p.domain=d.arn WHERE d.service='connecthealth' AND d.region=? AND d.kind='domain' AND d.parent='' ORDER BY d.seq")?.query_map([region],|row|Ok(json!({"domainId":row.get::<_,String>(0)?,"name":row.get::<_,String>(1)?,"enabled":row.get::<_,bool>(2)?})))?.collect::<rusqlite::Result<Vec<_>>>()?;
        commit(tx, cancelled)?;
        return Ok((200, json!({"domains":domains})));
    }
    let arn:String=tx.query_row("SELECT arn FROM aws_catalog_resources WHERE service='connecthealth' AND region=? AND kind='domain' AND parent='' AND id=?",[region,&m[2]],|row|row.get(0)).optional()?.ok_or(Error::Missing)?;
    if matches!(op, Operation::Start) {
        let revision = fresh()?;
        if !version(&revision) {
            return Err(Error::Internal);
        }
        one(tx.execute("INSERT INTO aws_health_appointment_practice VALUES(?,?,'none','none','[]') ON CONFLICT(domain) DO NOTHING",params![arn,revision])?)?;
        commit(tx, cancelled)?;
        return Ok((
            201,
            json!({"revision":revision,"appointments":[],"interactions":[]}),
        ));
    }
    let (mut revision,mut slots,raw):(String,[String;2],String)=tx.query_row("SELECT revision,first_slot,second_slot,interactions FROM aws_health_appointment_practice WHERE domain=?",[&arn],|row|Ok((row.get(0)?,[row.get(1)?,row.get(2)?],row.get(3)?))).optional()?.ok_or(Error::Missing)?;
    if let Operation::End(end) = op {
        one(tx.execute(
            "DELETE FROM aws_health_appointment_practice WHERE domain=? AND revision=?",
            params![arn, end.revision],
        )?)?;
        commit(tx, cancelled)?;
        return Ok((204, Value::Null));
    }
    let mut history: Vec<Interaction> = serde_json::from_str(&raw).map_err(|_| Error::Internal)?;
    if let Operation::Record(rec, i) = op {
        if revision != rec.revision {
            return Err(Error::Conflict);
        }
        history.truncate(19);
        history.insert(0, rec.apply(&mut slots, i)?);
        let next = fresh()?;
        if !version(&next) || next == revision {
            return Err(Error::Internal);
        }
        let encoded = serde_json::to_string(&history).map_err(|_| Error::Internal)?;
        one(tx.execute("UPDATE aws_health_appointment_practice SET revision=?,first_slot=?,second_slot=?,interactions=? WHERE domain=? AND revision=?",params![next,slots[0],slots[1],encoded,arn,revision])?)?;
        revision = next;
    }
    let appointments: Vec<_> = ["Visitor1", "Visitor2"]
        .into_iter()
        .zip(slots)
        .filter(|(_, s)| s != "none")
        .map(|(visitor, slot)| json!({"visitor":visitor,"slot":slot}))
        .collect();
    commit(tx, cancelled)?;
    Ok((
        200,
        json!({"revision":revision,"appointments":appointments,"interactions":history}),
    ))
}

fn commit(tx: rusqlite::Transaction<'_>, cancelled: impl FnOnce() -> bool) -> Result<()> {
    if cancelled() {
        return Err(Error::Cancelled);
    }
    tx.commit()?;
    Ok(())
}
