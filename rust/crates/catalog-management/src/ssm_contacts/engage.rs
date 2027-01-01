//! Engagements and their pages in the transaction of a request. No message
//! leaves the process: a page is a row for the team operator to read.
use super::{CHANNEL, CONTACT, ENGAGEMENT, MODEL, PAGE, plan};
use plan::{CODE, DUE, ENDS, LEFT, State, refuse};
use rusqlite::{Connection, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{internal, text},
    dispatch::Fields,
    generate::{Entropy, Generator},
    raw::Raw,
    references::Result,
    store::{self, Row, read, write},
    value::stamp,
};
use time::OffsetDateTime;

/// What the simulator keeps per Region. The pages of an engagement count from
/// its start, those of later stages included, because their creation cannot be
/// refused any more when they are due.
const ENGAGEMENTS: usize = 200;
const PAGES: i64 = 2000;

pub(super) const AT: &str = "simulatorAt";
pub(super) const ON: &str = "simulatorChannel";
pub(super) const STAGE: &str = "simulatorStage";

pub(crate) struct Desk<'a, 'd> {
    pub tx: &'a Transaction<'d>,
    pub account: &'a str,
    pub now: OffsetDateTime,
    pub entropy: &'a mut dyn Entropy,
}

pub(crate) fn found(result: store::Result<Row>) -> Result<Option<Row>> {
    match result {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(error) => Err(error.into()),
    }
}

/// The resource of an ARN, in any Region and of any kind.
pub(super) fn named(db: &Connection, arn: &str) -> Result<Option<Row>> {
    found(read::find_arn(db, MODEL, arn))
}

pub(super) fn millis(now: OffsetDateTime) -> i64 {
    now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

/// The engagements that have a page due until now. SQLite reads the others
/// without decoding them here.
pub(super) fn due(db: &Connection, region: &str, now: i64) -> Result<Vec<Row>> {
    let ids = db
        .prepare(&format!(
            "SELECT id FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND json_extract(document,'$.{DUE}')<=? ORDER BY seq"
        ))
        .and_then(|mut statement| {
            statement
                .query_map(params![MODEL, region, ENGAGEMENT, now], |row| row.get(0))?
                .collect::<rusqlite::Result<Vec<String>>>()
        })
        .map_err(store::Error::from)?;
    ids.iter()
        .map(|id| Ok(read::find_by(db, MODEL, region, ENGAGEMENT, "", id, "id")?))
        .collect()
}

pub(super) fn state(engagement: &Row) -> Result<State> {
    State::load(&engagement.document).ok_or_else(|| internal().into())
}

pub(super) fn drop(tx: &Transaction<'_>, engagement: &Row) -> Result<()> {
    write::delete_children(tx, MODEL, &engagement.region, &engagement.id, &[PAGE])?;
    write::delete_row(tx, engagement)?;
    Ok(())
}

impl Desk<'_, '_> {
    fn issue(&mut self, format: &str) -> Result<String> {
        Generator::parse(format)
            .and_then(|generator| generator.issue("", self.entropy))
            .map_err(|_| internal().into())
    }

    /// Create every page of a Region that is due until now. What reads pages
    /// or changes what decides them runs this first, so the result is the same
    /// as if the pages had been created at their time. The budget is left
    /// alone: a refusal here would also stop what gives room back.
    pub fn settle(&mut self, region: &str) -> Result<()> {
        for mut engagement in due(self.tx, region, millis(self.now))? {
            let state = state(&engagement)?;
            self.run(&mut engagement, state)?;
            write::update_unchecked(self.tx, &engagement)?;
        }
        Ok(())
    }

    /// Create the pages of one engagement that are due and keep the rest.
    fn run(&mut self, engagement: &mut Row, mut state: State) -> Result<()> {
        let now = millis(self.now);
        for page in state.due(now) {
            let Some(channel) = named(self.tx, &page.step.channel)?
                .filter(|channel| text(&channel.document, "ActivationStatus") == "ACTIVATED")
            else {
                continue;
            };
            let id = self.issue("uuid")?;
            let arn = format!(
                "arn:aws:ssm-contacts:{}:{}:page/{}/{id}",
                engagement.region, self.account, channel.parent
            );
            let mut document = Fields::from([
                ("PageArn".into(), Raw::String(arn.clone())),
                ("EngagementArn".into(), Raw::String(engagement.arn.clone())),
                ("ContactArn".into(), Raw::String(page.contact)),
                (AT.into(), Raw::String(plan::time(page.step.at))),
                (ON.into(), Raw::String(channel.arn)),
                (STAGE.into(), Raw::Number(page.stage.to_string())),
                (CODE.into(), Raw::String(self.issue("digits:6")?)),
            ]);
            for (member, of) in [
                ("simulatorType", "Type"),
                ("simulatorAddress", "DeliveryAddress"),
            ] {
                let value = channel.document.get(of).cloned().unwrap_or(Raw::Null);
                document.insert(member.into(), value);
            }
            write::insert_unchecked(
                self.tx,
                &Row {
                    service: MODEL.into(),
                    region: engagement.region.clone(),
                    kind: PAGE.into(),
                    parent: engagement.id.clone(),
                    name: id.clone(),
                    id,
                    arn,
                    document,
                    seq: write::next_seq(self.tx)?,
                    ..Row::default()
                },
            )?;
        }
        state.save(&mut engagement.document, now)?;
        Ok(())
    }

    /// Start an engagement of a contact. The document holds the members of
    /// StartEngagement that describe the message. The caller checks the budget.
    pub fn engage(&mut self, contact: &Row, mut document: Fields) -> Result<String> {
        let state = State::planned(contact, millis(self.now), |arn| named(self.tx, arn))?;
        self.make_room(&contact.region, state.pages() as i64)?;
        let id = self.issue("uuid")?;
        let arn = format!(
            "arn:aws:ssm-contacts:{}:{}:engagement/{}/{id}",
            contact.region, self.account, contact.name
        );
        for (member, value) in [
            ("EngagementArn", arn.clone()),
            ("ContactArn", contact.arn.clone()),
            ("StartTime", stamp::format(self.now)),
        ] {
            document.insert(member.into(), Raw::String(value));
        }
        let mut engagement = Row {
            service: MODEL.into(),
            region: contact.region.clone(),
            kind: ENGAGEMENT.into(),
            name: id.clone(),
            id,
            arn,
            document,
            seq: write::next_seq(self.tx)?,
            ..Row::default()
        };
        self.run(&mut engagement, state)?;
        write::insert_unchecked(self.tx, &engagement)?;
        Ok(engagement.arn)
    }

    /// Engage the contact of an ARN for another service of this process, in
    /// the Region of that contact.
    pub fn page(&mut self, arn: &str, document: Fields) -> Result<String> {
        let contact = named(self.tx, arn)?
            .filter(|contact| contact.kind == CONTACT)
            .ok_or_else(|| super::missing(CONTACT, arn))?;
        self.settle(&contact.region)?;
        self.engage(&contact, document)
    }

    /// Delete the oldest ended engagements until the Region has room for a new
    /// one with its pages. SQLite reads the others without decoding them here.
    fn make_room(&self, region: &str, mut pages: i64) -> Result<()> {
        let held = {
            let mut statement = self.tx.prepare(&format!(
                "SELECT id, json_extract(document,'$.StopTime') IS NOT NULL OR json_extract(document,'$.{ENDS}')<=?,
 json_extract(document,'$.{LEFT}') + (SELECT count(*) FROM aws_catalog_resources p WHERE p.service=e.service AND p.region=e.region AND p.kind=? AND p.parent=e.id)
 FROM aws_catalog_resources e WHERE service=? AND region=? AND kind=? ORDER BY seq"
            )).map_err(store::Error::from)?;
            statement
                .query_map(
                    params![millis(self.now), PAGE, MODEL, region, ENGAGEMENT],
                    |row| {
                        Ok((
                            row.get::<_, String>(0)?,
                            row.get::<_, bool>(1)?,
                            row.get::<_, i64>(2)?,
                        ))
                    },
                )
                .and_then(Iterator::collect::<rusqlite::Result<Vec<_>>>)
                .map_err(store::Error::from)?
        };
        let mut count = held.len();
        pages += held.iter().map(|(_, _, pages)| pages).sum::<i64>();
        for (id, over, freed) in held {
            if count < ENGAGEMENTS && pages <= PAGES {
                return Ok(());
            }
            if !over {
                continue;
            }
            drop(
                self.tx,
                &read::find_by(self.tx, MODEL, region, ENGAGEMENT, "", &id, "id")?,
            )?;
            count -= 1;
            pages -= freed;
        }
        if count >= ENGAGEMENTS || pages > PAGES {
            return Err(refuse(format!(
                "The simulator keeps {ENGAGEMENTS} engagements with {PAGES} pages per Region, and too few of them have ended; stop one first."
            ))
            .into());
        }
        Ok(())
    }
}

/// The ended engagements of a contact go with it: nothing else gives their
/// room back.
pub(super) fn forget(tx: &Transaction<'_>, contact: &Row, now: i64) -> Result<()> {
    for engagement in read::list(tx, MODEL, &contact.region, ENGAGEMENT, "")? {
        if text(&engagement.document, "ContactArn") == contact.arn
            && state(&engagement)?.over(&engagement.document, now)
        {
            drop(tx, &engagement)?;
        }
    }
    write::delete_children(tx, MODEL, &contact.region, &contact.id, &[CHANNEL])?;
    write::delete_row(tx, contact)?;
    Ok(())
}
