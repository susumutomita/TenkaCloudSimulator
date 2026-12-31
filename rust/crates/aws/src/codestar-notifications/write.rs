//! Notification rule mutations. The ingress supplies the authenticated owner kind,
//! clock and random bytes. SNS validates the grant and subscription topology in tx.
use super::*;
use rusqlite::Transaction;
use serde::Deserialize;
use sha2::{Digest, Sha256};

pub enum Owner<'a> {
    Administrator(&'a str),
    Principal(&'a str),
}
pub struct Writer<'a> {
    pub owner: Owner<'a>,
    pub region: &'a str,
    pub now_ms: i64,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Target {
    target_type: String,
    target_address: String,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Input {
    arn: Option<String>,
    name: Option<String>,
    event_type_ids: Option<Vec<String>>,
    resource: Option<String>,
    targets: Option<Vec<Target>>,
    detail_type: Option<String>,
    client_request_token: Option<String>,
    status: Option<String>,
}
type Grant<'a> = &'a mut dyn FnMut(&Transaction<'_>, &str) -> Result<i64, Error>;
type Decision<'a> = &'a mut dyn FnMut(&str, &str) -> bool;
const INVALID: Error = Error::ValidationException;

fn parse(body: &[u8], creation: bool) -> Result<Input, Error> {
    if body.len() > 64 << 10 {
        return Err(INVALID);
    }
    let input: Input = serde_json::from_slice(body).map_err(|_| INVALID)?;
    let values: serde_json::Map<String, Value> =
        serde_json::from_slice(body).map_err(|_| INVALID)?;
    if values.values().any(Value::is_null)
        || input.client_request_token.as_deref() == Some("")
        || (creation && input.arn.is_some())
        || (!creation && (input.resource.is_some() || input.client_request_token.is_some()))
    {
        return Err(INVALID);
    }
    Ok(input)
}
impl Input {
    fn validate(&self) -> Result<(), Error> {
        if let Some(name) = &self.name
            && (!(1..=64).contains(&name.len())
                || !name
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b"_ -".contains(&b)))
        {
            return Err(INVALID);
        }
        if self.detail_type.as_deref().is_some_and(|s| s != "BASIC")
            || self
                .status
                .as_deref()
                .is_some_and(|s| !matches!(s, "ENABLED" | "DISABLED"))
        {
            return Err(INVALID);
        }
        if let Some(events) = &self.event_type_ids
            && (!(1..=2).contains(&events.len())
                || events
                    .iter()
                    .any(|id| !matches!(id.as_str(), CREATED | UPDATED))
                || events.windows(2).any(|pair| pair[0] == pair[1]))
        {
            return Err(INVALID);
        }
        if let Some(targets) = &self.targets {
            if targets.len() > 10 {
                return Err(INVALID);
            }
            let mut seen = std::collections::BTreeSet::new();
            for t in targets {
                if t.target_type != "SNS"
                    || t.target_address.is_empty()
                    || !seen.insert(&t.target_address)
                {
                    return Err(INVALID);
                }
            }
        }
        if let Some(token) = &self.client_request_token
            && (token.len() > 256
                || !token
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b"_:/-".contains(&b)))
        {
            return Err(INVALID);
        }
        Ok(())
    }
    fn events(&self) -> Option<String> {
        let mut events = self.event_type_ids.clone()?;
        events.sort();
        Some(events.join(","))
    }
    fn enabled(&self) -> Option<bool> {
        self.status.as_deref().map(|s| s == "ENABLED")
    }
}
fn available(tx: &Transaction<'_>, region: &str, name: &str, old: &str) -> Result<(), Error> {
    let taken: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_notification_rules WHERE region=? AND name=? AND arn<>?)",
        [region, name, old],
        |r| r.get(0),
    )?;
    if !taken {
        Ok(())
    } else if old.is_empty() {
        Err(Error::ResourceAlreadyExistsException)
    } else {
        Err(INVALID)
    }
}

fn expect(count: usize, expected: usize) -> Result<(), Error> {
    if count != expected {
        return Err(Error::Internal);
    }
    Ok(())
}

fn replace(
    tx: &Transaction<'_>,
    region: &str,
    arn: &str,
    targets: &[Target],
    grant: Grant<'_>,
) -> Result<(), Error> {
    tx.execute(
        "DELETE FROM aws_notification_targets WHERE rule_arn=?",
        [arn],
    )?;
    for t in targets {
        let topic = &t.target_address;
        if !topic.starts_with(&format!("arn:aws:sns:{region}:000000000000:")) {
            return Err(INVALID);
        }
        let generation = grant(tx, topic)?;
        if generation <= 0 {
            return Err(Error::ConfigurationException);
        }
        let args = params![arn, topic, generation];
        expect(
            tx.execute("INSERT INTO aws_notification_targets VALUES(?,?,?)", args)?,
            1,
        )?;
        let actual: i64 = tx.query_row(
            "SELECT generation FROM aws_notification_targets WHERE rule_arn=? AND topic_arn=?",
            [arn, topic],
            |r| r.get(0),
        )?;
        if generation != actual {
            return Err(Error::Internal);
        }
    }
    let n: i64 = tx.query_row(
        "SELECT COUNT(*) FROM aws_notification_targets WHERE rule_arn=?",
        [arn],
        |r| r.get(0),
    )?;
    expect(n as usize, targets.len())
}

impl Writer<'_> {
    fn actor(&self) -> Result<&str, Error> {
        let name = match self.owner {
            Owner::Administrator(n) | Owner::Principal(n) => n,
        };
        if name.is_empty() {
            return Err(Error::AccessDeniedException);
        }
        Ok(name)
    }

    pub fn create(
        &self,
        db: &mut Connection,
        body: &[u8],
        random: [u8; 20],
        allowed: Decision<'_>,
        grant: Grant<'_>,
    ) -> Result<Value, Error> {
        let actor = self.actor()?;
        let input = parse(body, true)?;
        let tx = db.transaction()?;
        let (Some(name), Some(events), Some(source), Some(targets), Some(detail)) = (
            &input.name,
            input.events(),
            &input.resource,
            &input.targets,
            &input.detail_type,
        ) else {
            return Err(INVALID);
        };
        if source.is_empty() {
            return Err(INVALID);
        }
        input.validate()?;
        let enabled = input.enabled().unwrap_or(true);
        let mut addresses: Vec<_> = targets.iter().map(|t| &t.target_address).collect();
        addresses.sort();
        let identity = serde_json::to_string(&(name, source, &events, addresses, detail, enabled))
            .map_err(|_| Error::Internal)?
            .replace('&', "\\u0026")
            .replace('<', "\\u003c")
            .replace('>', "\\u003e")
            .replace('\u{2028}', "\\u2028")
            .replace('\u{2029}', "\\u2029");
        use std::fmt::Write;
        let mut fingerprint = String::with_capacity(64);
        for byte in Sha256::digest(identity.as_bytes()) {
            write!(fingerprint, "{byte:02x}").map_err(|_| Error::Internal)?;
        }
        let token = input.client_request_token.as_deref();
        let previous=tx.query_row("SELECT arn,fingerprint FROM aws_notification_rules WHERE region=? AND owner=? AND token=?",
 params![self.region,actor,token],|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?))).optional()?;
        let arn = match &previous {
            Some((arn, _)) => arn.clone(),
            None => {
                let mut arn = prefix(self.region);
                for b in random {
                    write!(arn, "{b:02x}").map_err(|_| Error::Internal)?;
                }
                arn
            }
        };
        if !allowed("codestar-notifications:CreateNotificationRule", &arn)
            || !allowed("codecommit:GetRepository", source)
        {
            return Err(Error::AccessDeniedException);
        }
        if let Some((_, saved)) = previous {
            if saved != fingerprint {
                return Err(INVALID);
            }
            tx.commit()?;
            return Ok(json!({"Arn":arn}));
        }
        if !source.starts_with(&format!("arn:aws:codecommit:{}:000000000000:", self.region)) {
            return Err(INVALID);
        }
        let repo: String = tx
            .query_row(
                "SELECT id FROM aws_catalog_resources
 WHERE service='codecommit' AND kind='repository' AND region=? AND parent='' AND arn=?",
                [self.region, source],
                |r| r.get(0),
            )
            .optional()?
            .ok_or(Error::ConfigurationException)?;
        available(&tx, self.region, name, "")?;
        let (team, per_repo): (i64, i64) = tx.query_row(
            "SELECT COUNT(*),COUNT(*) FILTER(WHERE source=?) FROM aws_notification_rules",
            [source],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if team >= 256 || per_repo >= 10 {
            return Err(Error::LimitExceededException);
        }
        let args = params![
            arn,
            self.region,
            name,
            actor,
            source,
            repo,
            self.now_ms,
            self.now_ms,
            enabled,
            events,
            token,
            fingerprint
        ];
        expect(tx.execute("INSERT INTO aws_notification_rules
 (arn,region,name,owner,source,repository_id,created_ms,updated_ms,generation,enabled,events,token,fingerprint)
 VALUES(?,?,?,?,?,?,?,?,1,?,?,?,?)",args)?,1)?;
        if matches!(self.owner, Owner::Principal(_)) {
            expect(
                tx.execute(
                    "INSERT INTO aws_notification_owners VALUES(?,?)",
                    [&arn, actor],
                )?,
                1,
            )?;
        }
        replace(&tx, self.region, &arn, targets, grant)?;
        let saved:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_notification_rules WHERE arn=? AND region=? AND name=? AND owner=?
 AND source=? AND repository_id=? AND created_ms=? AND updated_ms=? AND generation=1 AND enabled=? AND events=? AND token IS ? AND fingerprint=?)",
 args,|r|r.get(0))?;
        if !saved {
            return Err(Error::Internal);
        }
        if matches!(self.owner,Owner::Principal(_)) && !tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_notification_owners WHERE rule_arn=? AND principal=?)",[&arn,actor],|r|r.get::<_,bool>(0))?{return Err(Error::Internal)}
        tx.commit()?;
        Ok(json!({"Arn":arn}))
    }
}

#[derive(PartialEq)]
struct Saved {
    seq: i64,
    name: String,
    owner: String,
    source: String,
    repo: String,
    created: i64,
    updated: i64,
    generation: i64,
    enabled: bool,
    events: String,
}
fn read(tx: &Transaction<'_>, region: &str, arn: &str) -> Result<Saved, Error> {
    tx.query_row(
        "SELECT seq,name,owner,source,repository_id,created_ms,updated_ms,generation,enabled,events
 FROM aws_notification_rules WHERE region=? AND arn=?",
        [region, arn],
        |r| {
            Ok(Saved {
                seq: r.get(0)?,
                name: r.get(1)?,
                owner: r.get(2)?,
                source: r.get(3)?,
                repo: r.get(4)?,
                created: r.get(5)?,
                updated: r.get(6)?,
                generation: r.get(7)?,
                enabled: r.get(8)?,
                events: r.get(9)?,
            })
        },
    )
    .optional()?
    .ok_or(Error::ResourceNotFoundException)
}
impl Writer<'_> {
    pub fn update(
        &self,
        db: &mut Connection,
        body: &[u8],
        allowed: Decision<'_>,
        grant: Grant<'_>,
    ) -> Result<Value, Error> {
        self.actor()?;
        let input = parse(body, false)?;
        let arn = input.arn.as_deref().ok_or(INVALID)?;
        validate_arn(self.region, arn)?;
        if !allowed("codestar-notifications:UpdateNotificationRule", arn) {
            return Err(Error::AccessDeniedException);
        }
        let tx = db.transaction()?;
        let mut rule = read(&tx, self.region, arn)?;
        input.validate()?;
        if !allowed("codecommit:GetRepository", &rule.source) {
            return Err(Error::AccessDeniedException);
        }
        if let Some(name) = &input.name {
            available(&tx, self.region, name, arn)?;
            rule.name.clone_from(name);
        }
        if let Some(status) = input.enabled() {
            rule.enabled = status;
        }
        if let Some(events) = input.events() {
            rule.events = events;
        }
        if let Some(targets) = &input.targets {
            replace(&tx, self.region, arn, targets, grant)?;
        }
        tx.execute(
            "DELETE FROM aws_notification_outbox WHERE rule_arn=?",
            [arn],
        )?;
        let pending: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_notification_outbox WHERE rule_arn=?)",
            [arn],
            |r| r.get(0),
        )?;
        if pending {
            return Err(Error::Internal);
        }
        rule.updated = self.now_ms;
        expect(tx.execute("UPDATE aws_notification_rules SET name=?,updated_ms=?,enabled=?,events=?,generation=generation+1 WHERE arn=? AND generation=?",
 params![rule.name,rule.updated,rule.enabled,rule.events,arn,rule.generation])?,1)?;
        rule.generation = rule.generation.checked_add(1).ok_or(Error::Internal)?;
        if read(&tx, self.region, arn)? != rule {
            return Err(Error::Internal);
        }
        tx.commit()?;
        Ok(json!({}))
    }
}
