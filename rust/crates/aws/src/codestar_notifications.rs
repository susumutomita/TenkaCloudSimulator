//! CodeStar Notifications rule operations after the shared SDK and region checks.
#[path = "codestar_notifications/list.rs"]
mod list;
pub use list::list_rules;
#[path = "codestar_notifications/write.rs"]
mod write;
pub use write::{Owner, Writer};

const CREATED: &str = "codecommit-repository-branches-and-tags-created";
const UPDATED: &str = "codecommit-repository-branches-and-tags-updated";
fn prefix(region: &str) -> String {
    format!("arn:aws:codestar-notifications:{region}:000000000000:notificationrule/")
}
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
#[derive(Debug, PartialEq)]
pub enum Error {
    AccessDeniedException,
    ValidationException,
    Internal,
    InvalidNextTokenException,
    ResourceNotFoundException,
    ConfigurationException,
    ResourceAlreadyExistsException,
    LimitExceededException,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
pub fn delete_rule(
    db: &mut Connection,
    actor: &str,
    region: &str,
    arn: &str,
    allowed: impl FnOnce(&str, &str) -> bool,
) -> Result<Value, Error> {
    if actor.is_empty() {
        return Err(Error::AccessDeniedException);
    }
    let tx = db.transaction()?;
    validate_arn(region, arn)?;
    if !allowed("codestar-notifications:DeleteNotificationRule", arn) {
        return Err(Error::AccessDeniedException);
    }
    let generation: i64 = tx
        .query_row(
            "SELECT generation FROM aws_notification_rules WHERE region=? AND arn=?",
            [region, arn],
            |r| r.get(0),
        )
        .optional()?
        .ok_or(Error::ValidationException)?;
    if tx.execute(
        "DELETE FROM aws_notification_rules WHERE arn=? AND generation=?",
        params![arn, generation],
    )? != 1
    {
        return Err(Error::Internal);
    }
    let remains: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_notification_rules WHERE arn=?)",
        [arn],
        |r| r.get(0),
    )?;
    if remains {
        return Err(Error::Internal);
    }
    tx.commit()?;
    Ok(json!({"Arn":arn}))
}

fn validate_arn(region: &str, arn: &str) -> Result<(), Error> {
    let prefix = prefix(region);
    if !arn.strip_prefix(&prefix).is_some_and(|id| {
        id.len() == 40
            && id
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    }) {
        return Err(Error::ValidationException);
    }
    Ok(())
}

/// Supplied by the local SNS/SQS adapters, under this same transaction.
/// reachable requires an existing owner with a permitted queue and a live SNS grant.
pub struct Destination {
    pub generation: i64,
    pub reachable: bool,
}
pub fn describe_rule(
    db: &mut Connection,
    actor: &str,
    region: &str,
    arn: &str,
    allowed: impl FnOnce(&str, &str) -> bool,
    mut destination: impl FnMut(
        &rusqlite::Transaction<'_>,
        &str,
        &str,
        &str,
    ) -> Result<Destination, Error>,
) -> Result<Value, Error> {
    if actor.is_empty() {
        return Err(Error::AccessDeniedException);
    }
    validate_arn(region, arn)?;
    if !allowed("codestar-notifications:DescribeNotificationRule", arn) {
        return Err(Error::AccessDeniedException);
    }
    let tx = db.transaction()?;
    let (name, owner, source, created, updated, enabled, events) = tx
        .query_row(
            "SELECT name,owner,source,created_ms,updated_ms,enabled,events
  FROM aws_notification_rules WHERE region=? AND arn=?",
            [region, arn],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, i64>(3)?,
                    r.get::<_, i64>(4)?,
                    r.get::<_, bool>(5)?,
                    r.get::<_, String>(6)?,
                ))
            },
        )
        .optional()?
        .ok_or(Error::ResourceNotFoundException)?;
    let events=events.split(',').map(|id|{
 let label=if id==UPDATED{"Branches and tags: Updated"}else{"Branches and tags: Created"};
 json!({"EventTypeId":id,"ServiceName":"CodeCommit","ResourceType":"Repository","EventTypeName":label})
 }).collect::<Vec<_>>();
    let saved=tx.prepare("SELECT topic_arn,generation FROM aws_notification_targets WHERE rule_arn=? ORDER BY topic_arn")?
 .query_map([arn],|r|Ok((r.get::<_,String>(0)?,r.get::<_,i64>(1)?)))?.collect::<rusqlite::Result<Vec<_>>>()?;
    let mut targets = Vec::new();
    for (topic, generation) in saved {
        let current = destination(&tx, arn, &owner, &topic)?;
        let active=current.reachable && current.generation==generation && !tx.query_row(
 "SELECT EXISTS(SELECT 1 FROM aws_notification_outbox WHERE rule_arn=? AND topic_arn=? AND retry_ms>0)",
 [arn,&topic],|row|row.get::<_,bool>(0))?;
        let status = if active { "ACTIVE" } else { "UNREACHABLE" };
        targets.push(json!({"TargetType":"SNS","TargetAddress":topic,"TargetStatus":status}));
    }
    tx.commit()?;
    let status = if enabled { "ENABLED" } else { "DISABLED" };
    Ok(json!({
    "Arn":arn,"Name":name,"Resource":source,"Status":status,"CreatedBy":owner,
    "CreatedTimestamp":created as f64/1000.0,"LastModifiedTimestamp":updated as f64/1000.0,
    "EventTypes":events,"DetailType":"BASIC","Targets":targets
    }))
}
