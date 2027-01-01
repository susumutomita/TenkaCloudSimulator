//! Local read-only AWS Health. The shared catalog validates the AWS input
//! shape and signing region. The host supplies the account, clock and policy.
#[path = "health_events/fixture.rs"]
mod fixture;
#[path = "health_events/query.rs"]
mod query;
pub use fixture::Catalog;
use fixture::{CATEGORIES, Entity, Event, Kind};
use query::{Filter, page};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    InvalidFixture,
    ValidationException,
    UnknownOperationException,
    AccessDeniedException,
    UnsupportedLocale,
    InvalidPaginationToken,
    Internal,
}
type Result<T> = std::result::Result<T, Error>;
const INVALID: Error = Error::ValidationException;

fn digest(s: &str, n: usize) -> String {
    use std::fmt::Write;
    let mut out = String::with_capacity(n * 2);
    for byte in &Sha256::digest(s.as_bytes())[..n] {
        write!(out, "{byte:02x}").expect("String write");
    }
    out
}
fn encoded(v: &impl serde::Serialize) -> Result<String> {
    Ok(serde_json::to_string(v)
        .map_err(|_| Error::Internal)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}
fn seconds(ms: i64) -> Value {
    json!(ms as f64 / 1000.)
}
impl Event {
    fn status(&self, now: i64) -> &'static str {
        if now < self.start {
            "upcoming"
        } else if self.end.is_some_and(|end| now >= end) {
            "closed"
        } else {
            "open"
        }
    }
    fn last(&self, now: i64) -> i64 {
        [Some(self.start), self.end]
            .into_iter()
            .flatten()
            .filter(|&t| t <= now)
            .fold(self.updated, i64::max)
    }
    fn visible(&self, now: i64, account: &str) -> bool {
        (self.event_scope_code == "PUBLIC" || self.affected_accounts.iter().any(|a| a == account))
            && self.end.is_none_or(|end| now < end + 90 * 86400000)
    }
    fn affected<'a>(&'a self, account: &'a str) -> impl Iterator<Item = &'a Entity> {
        self.entities
            .iter()
            .filter(move |e| e.aws_account_id == account)
    }
    fn view(&self, kind: &Kind, now: i64) -> Value {
        let mut v = json!({"arn":self.arn,"service":kind.service,"eventTypeCode":kind.code,"eventTypeCategory":kind.category,"region":self.region,"startTime":seconds(self.start),"lastUpdatedTime":seconds(self.last(now)),"statusCode":self.status(now),"eventScopeCode":self.event_scope_code});
        if !self.availability_zone.is_empty() {
            v["availabilityZone"] = json!(self.availability_zone)
        }
        if let Some(end) = self.end {
            v["endTime"] = seconds(end)
        }
        if !kind.actionability.is_empty() {
            v["actionability"] = json!(kind.actionability)
        }
        if !kind.personas.is_empty() {
            v["personas"] = json!(kind.personas)
        }
        v
    }
}
impl Entity {
    fn view(&self, event: &str) -> Value {
        let mut v = json!({"eventArn":event,"entityArn":self.arn,"entityValue":self.entity_value,"awsAccountId":self.aws_account_id,"lastUpdatedTime":seconds(self.updated),"statusCode":self.status_code});
        if !self.entity_url.is_empty() {
            v["entityUrl"] = json!(self.entity_url)
        }
        if !self.metadata.is_empty() {
            v["entityMetadata"] = json!(self.metadata)
        }
        v
    }
}
fn named(input: &Value, max: usize) -> Result<Vec<&str>> {
    let values = input["eventArns"].as_array().ok_or(INVALID)?;
    if !(1..=max).contains(&values.len()) {
        return Err(INVALID);
    }
    values
        .iter()
        .map(|a| a.as_str().filter(|s| !s.is_empty()).ok_or(INVALID))
        .collect()
}
impl Catalog {
    /// Takes an already model-validated JSON 1.1 request. No account or clock
    /// can be selected through request fields.
    pub fn read(
        &self,
        op: &str,
        input: &Value,
        account: &str,
        now: i64,
        mut allowed: impl FnMut(&str, &str) -> bool,
    ) -> Result<Value> {
        if !input.is_object() {
            return Err(INVALID);
        }
        let resources = match op {
            "DescribeEventDetails" => named(input, 10)?,
            "DescribeAffectedEntities" => named(&input["filter"], 10)?,
            "DescribeEntityAggregates"
            | "DescribeEventAggregates"
            | "DescribeEvents"
            | "DescribeEventTypes" => vec!["*"],
            _ => return Err(Error::UnknownOperationException),
        };
        if input.get("locale").is_some_and(|v| v != "en") {
            return Err(Error::UnsupportedLocale);
        }
        let action = format!("health:{op}");
        if resources.iter().any(|arn| !allowed(&action, arn)) {
            return Err(Error::AccessDeniedException);
        }
        let filter = Filter::new(input.get("filter"))?;
        let kinds = self.kinds();
        let visible = || self.events().iter().filter(|e| e.visible(now, account));
        let find = |arn: &str| visible().find(|e| e.arn == arn);
        let list = |member, items| page(self, op, input, member, items);
        match op {
            "DescribeEvents" | "DescribeEventAggregates" => {
                let mut matches = visible()
                    .filter(|e| filter.event(e, &kinds[e.kind], account, now))
                    .collect::<Vec<_>>();
                if op == "DescribeEventAggregates" {
                    if input["aggregateField"] != "eventTypeCategory" {
                        return Err(INVALID);
                    }
                    let mut items = vec![];
                    for category in CATEGORIES {
                        let count = matches
                            .iter()
                            .filter(|e| kinds[e.kind].category == category)
                            .count();
                        if count > 0 {
                            items.push(json!({"aggregateValue":category,"count":count}))
                        }
                    }
                    return list("eventAggregates", items);
                }
                matches.sort_by_key(|e| (std::cmp::Reverse(e.last(now)), &e.arn));
                list(
                    "events",
                    matches
                        .iter()
                        .map(|e| e.view(&kinds[e.kind], now))
                        .collect(),
                )
            }
            "DescribeEventTypes" => list(
                "eventTypes",
                kinds
                    .iter()
                    .filter(|k| filter.kind(k))
                    .map(|k| json!(k))
                    .collect(),
            ),
            "DescribeEventDetails" => {
                let (mut success, mut failed) = (vec![], vec![]);
                for arn in resources {
                    if let Some(ev) = find(arn) {
                        let mut detail = json!({"event":ev.view(&kinds[ev.kind],now),"eventDescription":{"latestDescription":ev.description}});
                        if !ev.metadata.is_empty() {
                            detail["eventMetadata"] = json!(ev.metadata)
                        }
                        success.push(detail)
                    } else {
                        failed.push(json!({"eventArn":arn,"errorName":"ResourceNotFoundException","errorMessage":"The event does not exist or is not visible to this account."}))
                    }
                }
                Ok(json!({"successfulSet":success,"failedSet":failed}))
            }
            "DescribeAffectedEntities" => {
                let mut seen = BTreeSet::new();
                let mut items = vec![];
                for ev in resources
                    .into_iter()
                    .filter(|arn| seen.insert(*arn))
                    .filter_map(find)
                {
                    items.extend(
                        ev.affected(account)
                            .filter(|ent| filter.entity(ent))
                            .map(|ent| ent.view(&ev.arn)),
                    );
                }
                list("entities", items)
            }
            "DescribeEntityAggregates" => {
                let events = if input.get("eventArns").is_some() {
                    let mut seen = BTreeSet::new();
                    named(input, 50)?
                        .into_iter()
                        .filter(|a| seen.insert(*a))
                        .filter_map(find)
                        .collect::<Vec<_>>()
                } else {
                    visible().collect()
                };
                let mut items = vec![];
                for e in events {
                    let mut statuses = BTreeMap::new();
                    for ent in e.affected(account) {
                        *statuses.entry(&ent.status_code).or_insert(0usize) += 1;
                    }
                    items.push(json!({"eventArn":e.arn,"count":statuses.values().sum::<usize>(),"statuses":statuses}))
                }
                Ok(json!({"entityAggregates":items}))
            }
            _ => Err(Error::UnknownOperationException),
        }
    }
}
