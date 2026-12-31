//! DeleteNotificationRule preserves the generation selected under the actor's IAM decision.
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
#[derive(Debug, PartialEq)]
pub enum Error {
    AccessDeniedException,
    ValidationException,
    Internal,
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
    let prefix = format!("arn:aws:codestar-notifications:{region}:000000000000:notificationrule/");
    if !arn.strip_prefix(&prefix).is_some_and(|id| {
        id.len() == 40
            && id
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    }) {
        return Err(Error::ValidationException);
    }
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
