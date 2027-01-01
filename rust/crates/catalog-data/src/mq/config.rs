//! Configurations and their revisions. The first revision comes with the
//! configuration and has no document.
use super::{
    Call, Page, arn, broker::Broker, by_id, change, conflict, damaged, data, insert, invalid,
    limit, millis, missing, rules, stored_time,
};
use rusqlite::{OptionalExtension as _, params};
use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Input, document, issue, plain, reply, text},
    dispatch::Fields,
    project::Projection,
    references::Result,
    store::{Error, Row, read, write},
};

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Revision {
    created: String,
    pub revision: i64,
    description: String,
}
impl Revision {
    fn answer(&self) -> Value {
        let mut answer = json!({"Revision": self.revision, "Created": self.created});
        if !self.description.is_empty() {
            answer["Description"] = self.description.as_str().into();
        }
        answer
    }
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Configuration {
    name: String,
    id: String,
    created: String,
    authentication_strategy: String,
    pub engine_type: String,
    engine_version: String,
    pub latest_revision: Revision,
}
impl Configuration {
    pub fn of(row: &Row) -> Result<Self> {
        serde_json::from_value::<Self>(plain(&row.document)?)
            .ok()
            .filter(|configuration| configuration.latest_revision.revision >= 1)
            .ok_or_else(|| damaged("configuration").into())
    }

    fn description(&self, row: &Row) -> Value {
        let mut answer = json!({
            "Arn": row.arn,
            "Created": self.created,
            "EngineType": self.engine_type,
            "Id": self.id,
            "Name": self.name,
            "AuthenticationStrategy": self.authentication_strategy,
            "LatestRevision": self.latest_revision.answer(),
            "Tags": row.tags,
        });
        for (member, value) in [
            ("EngineVersion", &self.engine_version),
            ("Description", &self.latest_revision.description),
        ] {
            if !value.is_empty() {
                answer[member] = value.as_str().into();
            }
        }
        answer
    }
}

/// The configuration of a request. Its ID alone makes its ARN, so access is
/// decided before the read.
fn target(q: &mut Call<'_, '_, '_, '_>) -> Result<(Row, Configuration)> {
    let id = text(q.input, "ConfigurationId");
    let arn = arn(q, &format!("configuration:{id}"));
    q.auth.authorize(&arn)?;
    let row = by_id(q.db, &q.call.region, "configuration", id)?
        .ok_or_else(|| missing(&format!("Configuration {id}")))?;
    let configuration = Configuration::of(&row)?;
    Ok((row, configuration))
}

pub(super) fn create(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let name = text(q.input, "Name");
    if !rules::word(name, 1..=150, b"._~-") {
        return Err(invalid(
            "Name must be 1-150 characters of letters, digits, dashes, periods, underscores and tildes.",
        )
        .into());
    }
    let version = text(q.input, "EngineVersion");
    if version.len() > 32 {
        return Err(invalid("EngineVersion is too long.").into());
    }
    let tags = rules::tags(q.input)?;
    rules::strategy(q.input)?;
    let now = stored_time(millis(q))?;
    let id = issue(q, "hex:32:c-")?;
    let arn = arn(q, &format!("configuration:{id}"));
    let revision = json!({"Created": now, "Revision": 1});
    let mut answer = json!({
        "Arn": arn,
        "AuthenticationStrategy": rules::STRATEGY,
        "Created": now,
        "Id": id,
        "Name": name,
        "LatestRevision": revision,
    });
    let result = reply(q, &answer)?;
    answer["EngineType"] = text(q.input, "EngineType").into();
    if !version.is_empty() {
        answer["EngineVersion"] = version.into();
    }
    let row = Row {
        service: "mq".into(),
        region: q.call.region.clone(),
        kind: "configuration".into(),
        id,
        name: name.into(),
        arn,
        document: document(&answer)?,
        tags,
        ..Row::default()
    };
    change(q, |q, tx| {
        let count = read::count_kind(tx, "mq", &q.call.region, "configuration", "")?;
        if count >= rules::CONFIGURATIONS {
            return Err(
                limit("The simulator supports at most 100 configurations per Region.").into(),
            );
        }
        insert(tx, row)
    })?;
    Ok(result)
}

pub(super) fn describe(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, configuration) = target(q)?;
    reply(q, &configuration.description(&row))
}

pub(super) fn list(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let page = Page::of(q, "")?;
    let rows = read::list(q.db, "mq", &q.call.region, "configuration", "")?;
    let rows = rows
        .iter()
        .map(|row| Ok((row.seq, Configuration::of(row)?.description(row))));
    let answer = json!({"MaxResults": page.limit});
    let answer = page.cut(q, rows, "Configurations", answer)?;
    reply(q, &answer)
}

pub(super) fn update(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (mut row, configuration) = target(q)?;
    let content = text(q.input, "Data");
    data::check(&configuration.engine_type, content)?;
    let latest = Revision {
        created: stored_time(millis(q))?,
        revision: configuration.latest_revision.revision.saturating_add(1),
        description: text(q.input, "Description").into(),
    };
    if latest.revision > rules::REVISIONS {
        return Err(
            limit("The simulator supports at most 100 revisions per configuration.").into(),
        );
    }
    let mut changed = plain(&row.document)?;
    changed["LatestRevision"] = latest.answer();
    row.document = document(&changed)?;
    change(q, |_, tx| {
        // First the row: of two updates at once, one wins and the other is a
        // conflict before it stores a revision.
        write::update_row(tx, &row)?;
        Ok(write::exactly_one(tx.execute(
            "INSERT INTO aws_mq_revisions(config,revision,description,data,created) VALUES(?,?,?,?,?)",
            params![row.arn, latest.revision, latest.description, content, latest.created],
        ))?)
    })?;
    reply(
        q,
        &json!({
            "Arn": row.arn,
            "Created": configuration.created,
            "Id": configuration.id,
            "Name": configuration.name,
            "LatestRevision": latest.answer(),
        }),
    )
}

pub(super) fn delete(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, _) = target(q)?;
    let now = millis(q);
    change(q, |q, tx| {
        for user in read::list(tx, "mq", &q.call.region, "broker", "")? {
            let broker = Broker::of(&user)?;
            if broker.state(now).is_some() && broker.uses(&row.id) {
                return Err(conflict(format!(
                    "The configuration is in use by broker {}.",
                    user.id
                ))
                .into());
            }
        }
        Ok(write::delete_row(tx, &row)?)
    })?;
    reply(q, &json!({"ConfigurationId": row.id}))
}

pub(super) fn describe_revision(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, _) = target(q)?;
    let asked = text(q.input, "ConfigurationRevision");
    let number = rules::revision(asked)?;
    if number == 1 {
        return Err(invalid("Revision 1 was created with the configuration; this simulator stores no document for it and refuses to invent one.").into());
    }
    let found =
        q.db.query_row(
            "SELECT description, data, created FROM aws_mq_revisions WHERE config=? AND revision=?",
            params![row.arn, number],
            |row| {
                let text = |column| row.get::<_, String>(column);
                Ok((text(0)?, text(1)?, text(2)?))
            },
        )
        .optional()
        .map_err(Error::from)?;
    let (description, data, created) =
        found.ok_or_else(|| missing(&format!("Revision {asked}")))?;
    let mut answer = json!({"ConfigurationId": row.id, "Created": created, "Data": data});
    if !description.is_empty() {
        answer["Description"] = description.into();
    }
    reply(q, &answer)
}

fn revisions(
    q: &Call<'_, '_, '_, '_>,
    row: &Row,
    configuration: Configuration,
) -> Result<Vec<Revision>> {
    let latest = configuration.latest_revision;
    let first = if latest.revision == 1 {
        latest
    } else {
        Revision {
            created: configuration.created,
            revision: 1,
            description: String::new(),
        }
    };
    let later = || {
        let mut statement = q.db.prepare(
            "SELECT revision, description, created FROM aws_mq_revisions WHERE config=? ORDER BY revision",
        )?;
        let later = statement.query_map([&row.arn], |row| {
            Ok(Revision {
                revision: row.get(0)?,
                description: row.get(1)?,
                created: row.get(2)?,
            })
        })?;
        later.collect::<rusqlite::Result<Vec<_>>>()
    };
    let mut revisions = vec![first];
    revisions.extend(later().map_err(Error::from)?);
    Ok(revisions)
}

pub(super) fn list_revisions(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, configuration) = target(q)?;
    let page = Page::of(q, &row.id)?;
    let revisions = revisions(q, &row, configuration)?;
    let revisions = revisions
        .iter()
        .map(|revision| Ok((revision.revision, revision.answer())));
    let answer = json!({"ConfigurationId": row.id, "MaxResults": page.limit});
    let answer = page.cut(q, revisions, "Revisions", answer)?;
    reply(q, &answer)
}
