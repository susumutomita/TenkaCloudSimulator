//! Amazon MQ: configurations with their revisions, brokers and ActiveMQ users.
//! A broker changes its state by the clock alone and serves no endpoint. The
//! revisions after the first and the users have tables of their own and go
//! with the row that owns them.
mod broker;
mod config;
mod data;
mod replay;
mod rules;
#[cfg(test)]
mod tests;
mod user;
mod xml;

use rusqlite::{Connection, Transaction};
use serde_json::Value;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    raw::Raw,
    references::Result,
    store::{
        self, Error, Row,
        page::{page_after, page_token},
        read,
    },
    value::{Failure, stamp},
};
use time::OffsetDateTime;

type Call<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;

pub(crate) const HOOKS: &[Attachment] = &[
    ("mq.Resources.broker.gone", Hook::Gone(broker::gone)),
    ("mq.CreateBroker.handle", Hook::Handle(broker::create)),
    ("mq.DescribeBroker.handle", Hook::Handle(broker::describe)),
    ("mq.ListBrokers.handle", Hook::Handle(broker::list)),
    ("mq.UpdateBroker.handle", Hook::Handle(broker::update)),
    ("mq.RebootBroker.handle", Hook::Handle(broker::reboot)),
    ("mq.DeleteBroker.handle", Hook::Handle(broker::delete)),
    (
        "mq.CreateConfiguration.handle",
        Hook::Handle(config::create),
    ),
    (
        "mq.DescribeConfiguration.handle",
        Hook::Handle(config::describe),
    ),
    ("mq.ListConfigurations.handle", Hook::Handle(config::list)),
    (
        "mq.UpdateConfiguration.handle",
        Hook::Handle(config::update),
    ),
    (
        "mq.DeleteConfiguration.handle",
        Hook::Handle(config::delete),
    ),
    (
        "mq.DescribeConfigurationRevision.handle",
        Hook::Handle(config::describe_revision),
    ),
    (
        "mq.ListConfigurationRevisions.handle",
        Hook::Handle(config::list_revisions),
    ),
    ("mq.CreateUser.handle", Hook::Handle(user::create)),
    ("mq.DescribeUser.handle", Hook::Handle(user::describe)),
    ("mq.ListUsers.handle", Hook::Handle(user::list)),
    ("mq.UpdateUser.handle", Hook::Handle(user::update)),
    ("mq.DeleteUser.handle", Hook::Handle(user::delete)),
];

/// A refusal of a kind, with the code that the service gives it.
fn refused(kind: &str, message: impl Into<String>) -> Failure {
    fault(kind, "", message)
}
fn invalid(message: impl Into<String>) -> Failure {
    refused("validation", message)
}
fn unsupported(message: impl Into<String>) -> Failure {
    refused("unsupported", message)
}
fn conflict(message: impl Into<String>) -> Failure {
    refused("conflict", message)
}
fn limit(message: impl Into<String>) -> Failure {
    refused("limit", message)
}
fn missing(what: &str) -> Failure {
    refused("notfound", format!("{what} was not found."))
}
fn damaged(what: &str) -> Failure {
    refused("internal", format!("stored Amazon MQ {what} is invalid"))
}

/// The time of the request in the milliseconds that the store keeps.
fn millis(q: &Call<'_, '_, '_, '_>) -> i64 {
    let millis = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000);
    i64::try_from(millis).unwrap_or(i64::MAX)
}

fn stored_time(millis: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(millis) * 1_000_000)
        .map(stamp::format)
        .map_err(|_| Error::Invalid("Amazon MQ time").into())
}

fn arn(q: &Call<'_, '_, '_, '_>, resource: &str) -> String {
    let (region, account) = (&q.call.region, q.env.account);
    format!("arn:aws:mq:{region}:{account}:{resource}")
}

fn by_id(db: &Connection, region: &str, kind: &str, id: &str) -> store::Result<Option<Row>> {
    match read::find_by(db, "mq", region, kind, "", id, "id") {
        Ok(row) => Ok(Some(row)),
        Err(Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(error) => Err(error),
    }
}

/// Run a change in one transaction.
fn change<T>(
    q: &mut Call<'_, '_, '_, '_>,
    run: impl FnOnce(&mut Call<'_, '_, '_, '_>, &Transaction<'_>) -> Result<T>,
) -> Result<T> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let result = run(q, &tx)?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

/// A new row of the shared table, which takes the next place in it.
fn insert(tx: &Transaction<'_>, mut row: Row) -> Result<()> {
    row.seq = store::write::next_seq(tx)?;
    Ok(store::write::insert_row(tx, &row)?)
}

/// The part of a list that a request asks for. Its range and default are
/// those of the official documentation.
struct Page<'a> {
    limit: usize,
    after: i64,
    scope: &'a str,
}
impl<'a> Page<'a> {
    fn of(q: &Call<'_, '_, '_, '_>, scope: &'a str) -> Result<Self> {
        let mut page = Self {
            limit: 20,
            after: 0,
            scope,
        };
        if let Some(Raw::Number(limit)) = q.input.get("MaxResults") {
            page.limit = limit
                .parse()
                .ok()
                .filter(|limit| (5..=100).contains(limit))
                .ok_or_else(|| invalid("MaxResults must be an integer from 5 to 100."))?;
        }
        if q.input.contains_key("NextToken") {
            let token = text(q.input, "NextToken");
            page.after = page_after(token, q.call.name, &q.call.region, scope)
                .ok_or_else(|| invalid("The NextToken does not belong to this request."))?;
        }
        Ok(page)
    }

    /// Put the items of this page and the token of the next one in an answer.
    fn cut(
        &self,
        q: &Call<'_, '_, '_, '_>,
        items: impl IntoIterator<Item = Result<(i64, Value)>>,
        member: &str,
        mut answer: Value,
    ) -> Result<Value> {
        let (mut page, mut last) = (Vec::new(), 0);
        for item in items {
            let (place, item) = item?;
            if place <= self.after {
                continue;
            }
            if page.len() == self.limit {
                let token = page_token(q.call.name, &q.call.region, self.scope, last);
                answer["NextToken"] = token.into();
                break;
            }
            page.push(item);
            last = place;
        }
        answer[member] = page.into();
        Ok(answer)
    }
}

/// An answer without members.
fn done() -> Result<Fields> {
    Ok(Fields::new())
}
