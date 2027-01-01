//! The users of an ActiveMQ broker. A change of a user writes the row of its
//! broker too, so a broker that is deleted at the same time keeps none.
use super::{
    Call, Page,
    broker::{self, Broker},
    change, conflict, damaged, done, invalid, limit, missing, rules,
};
use rusqlite::{Connection, OptionalExtension as _, Transaction, params};
use serde_json::json;
use tenka_sim_aws_catalog::{
    attach::{Input, reply, text},
    dispatch::Fields,
    project::Projection,
    references::Result,
    store::{Error, Row, write},
};

fn target(q: &mut Call<'_, '_, '_, '_>) -> Result<(Row, Broker)> {
    let (row, broker) = broker::target(q)?;
    if broker.engine_type != "ACTIVEMQ" {
        return Err(
            invalid("User operations apply to Amazon MQ for ActiveMQ brokers only.").into(),
        );
    }
    Ok((row, broker))
}

/// Whether a user can open the console, and its groups.
fn find(db: &Connection, broker: &str, name: &str) -> Result<Option<(bool, Vec<String>)>> {
    let found = db
        .query_row(
            "SELECT console, groups FROM aws_mq_users WHERE broker=? AND username=?",
            [broker, name],
            |row| Ok((row.get::<_, i64>(0)? == 1, row.get::<_, String>(1)?)),
        )
        .optional()
        .map_err(Error::from)?;
    let Some((console, groups)) = found else {
        return Ok(None);
    };
    let groups = serde_json::from_str(&groups).map_err(|_| damaged("user"))?;
    Ok(Some((console, groups)))
}

pub(super) fn names(db: &Connection, broker: &str) -> Result<Vec<String>> {
    let names = || {
        let mut statement =
            db.prepare("SELECT username FROM aws_mq_users WHERE broker=? ORDER BY id")?;
        let names = statement.query_map([broker], |row| row.get(0))?;
        names.collect::<rusqlite::Result<_>>()
    };
    Ok(names().map_err(Error::from)?)
}

fn groups(user: &rules::User) -> String {
    json!(user.groups).to_string()
}

pub(super) fn insert(tx: &Transaction<'_>, broker: &str, user: &rules::User) -> Result<()> {
    Ok(write::exactly_one(tx.execute(
        "INSERT INTO aws_mq_users(broker,username,console,groups) VALUES(?,?,?,?)",
        params![broker, user.name, user.console, groups(user)],
    ))?)
}

pub(super) fn create(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, broker) = target(q)?;
    let user = rules::user(&broker.engine_type, q.input)?;
    broker.writable(q)?;
    change(q, |_, tx| {
        if find(tx, &row.arn, &user.name)?.is_some() {
            return Err(conflict(format!("User {} already exists.", user.name)).into());
        }
        if names(tx, &row.arn)?.len() >= rules::USERS {
            return Err(limit("The simulator supports at most 100 users per broker.").into());
        }
        write::update_row(tx, &row)?;
        insert(tx, &row.arn, &user)
    })?;
    done()
}

pub(super) fn describe(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, _) = target(q)?;
    let name = text(q.input, "Username");
    let (console, groups) =
        find(q.db, &row.arn, name)?.ok_or_else(|| missing(&format!("User {name}")))?;
    reply(
        q,
        &json!({
            "BrokerId": row.id,
            "Username": name,
            "ConsoleAccess": console,
            "Groups": groups,
        }),
    )
}

pub(super) fn list(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, _) = target(q)?;
    let page = Page::of(q, &row.id)?;
    let users = || {
        let mut statement = q.db.prepare(
            "SELECT id, username FROM aws_mq_users WHERE broker=? AND id>? ORDER BY id LIMIT ?",
        )?;
        let most = i64::try_from(page.limit)
            .unwrap_or(i64::MAX)
            .saturating_add(1);
        let users = statement.query_map(params![row.arn, page.after, most], |row| {
            Ok((row.get(0)?, row.get::<_, String>(1)?))
        })?;
        users.collect::<rusqlite::Result<Vec<(i64, String)>>>()
    };
    let users = users().map_err(Error::from)?;
    let users = users
        .into_iter()
        .map(|(id, name)| Ok((id, json!({"Username": name}))));
    let answer = json!({"BrokerId": row.id, "MaxResults": page.limit});
    let answer = page.cut(q, users, "Users", answer)?;
    reply(q, &answer)
}

pub(super) fn update(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, broker) = target(q)?;
    let mut user = rules::user(&broker.engine_type, q.input)?;
    broker.writable(q)?;
    change(q, |q, tx| {
        let (console, kept) = find(tx, &row.arn, &user.name)?
            .ok_or_else(|| missing(&format!("User {}", user.name)))?;
        if !q.input.contains_key("ConsoleAccess") {
            user.console = console;
        }
        if !q.input.contains_key("Groups") {
            user.groups = kept;
        }
        write::update_row(tx, &row)?;
        Ok(write::exactly_one(tx.execute(
            "UPDATE aws_mq_users SET console=?, groups=? WHERE broker=? AND username=?",
            params![user.console, groups(&user), row.arn, user.name],
        ))?)
    })?;
    done()
}

pub(super) fn delete(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, broker) = target(q)?;
    broker.writable(q)?;
    change(q, |q, tx| {
        let name = text(q.input, "Username");
        find(tx, &row.arn, name)?.ok_or_else(|| missing(&format!("User {name}")))?;
        write::update_row(tx, &row)?;
        Ok(write::exactly_one(tx.execute(
            "DELETE FROM aws_mq_users WHERE broker=? AND username=?",
            [&row.arn, name],
        ))?)
    })?;
    done()
}
