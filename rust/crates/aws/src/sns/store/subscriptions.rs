use super::*;

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct Subscription {
    pub arn: String,
    pub topic_arn: String,
    pub protocol: String,
    pub endpoint: String,
}
fn missing_subscription() -> Error {
    Error("NotFoundException", "Subscription does not exist.".into())
}
fn read(r: &Row<'_>) -> rusqlite::Result<Subscription> {
    Ok(Subscription {
        arn: r.get(0)?,
        topic_arn: r.get(1)?,
        protocol: r.get(2)?,
        endpoint: r.get(3)?,
    })
}
pub(super) fn verify_subscription(db: &Connection, s: &Subscription) -> Result<()> {
    expect_count(
        db,
        1,
        "SELECT count(*) FROM aws_sns_subscriptions WHERE arn=? AND topic_arn=? AND protocol=? AND endpoint=?",
        params![s.arn, s.topic_arn, s.protocol, s.endpoint],
    )
}
pub(crate) fn subscribe(
    tx: &Transaction<'_>,
    host: &dyn Host,
    topic: &Topic,
    protocol: &str,
    endpoint: &str,
) -> Result<Subscription> {
    require(tx, &topic.arn)?;
    if let Some(s)=tx.query_row("SELECT arn,topic_arn,protocol,endpoint FROM aws_sns_subscriptions WHERE topic_arn=? AND protocol=? AND endpoint=?",params![topic.arn,protocol,endpoint],read).optional()?{
 return Ok(s)
 }
    if count(tx, "SELECT count(*) FROM aws_sns_subscriptions", [])? >= SUBSCRIPTIONS {
        return Err(limit("Simulator subscription limit reached."));
    }
    let s = Subscription {
        arn: format!("{}:{}", topic.arn, id(host)?),
        topic_arn: topic.arn.clone(),
        protocol: protocol.into(),
        endpoint: endpoint.into(),
    };
    checked(
        tx.execute(
            "INSERT INTO aws_sns_subscriptions VALUES(?,?,?,?,?)",
            params![s.arn, s.topic_arn, s.protocol, s.endpoint, now(host)],
        )? == 1,
    )?;
    verify_subscription(tx, &s)?;
    require(tx, &topic.arn)?;
    Ok(s)
}
pub(crate) fn get_subscription(db: &Connection, arn: &str) -> Result<Subscription> {
    db.query_row(
        "SELECT arn,topic_arn,protocol,endpoint FROM aws_sns_subscriptions WHERE arn=?",
        [arn],
        read,
    )
    .optional()?
    .ok_or_else(missing_subscription)
}
pub(crate) fn retained_subscription(
    db: &Connection,
    arn: &str,
    topic: &str,
    region: &str,
) -> Result<Subscription> {
    db.query_row("SELECT s.arn,s.topic_arn,s.protocol,s.endpoint FROM aws_sns_subscriptions s JOIN aws_sns_topics t ON t.arn=s.topic_arn WHERE s.arn=? AND s.topic_arn=? AND t.region=?",[arn,topic,region],read).optional()?.ok_or_else(missing_subscription)
}
pub(crate) fn unsubscribe(tx: &Transaction<'_>, arn: &str) -> Result<()> {
    if tx.execute("DELETE FROM aws_sns_subscriptions WHERE arn=?", [arn])? == 0 {
        return Err(missing_subscription());
    }
    expect_count(
        tx,
        0,
        "SELECT count(*) FROM aws_sns_subscriptions WHERE arn=?",
        [arn],
    )
}
fn list(db: &Connection, sql: &str, key: &str) -> Result<Vec<Subscription>> {
    let mut q = db.prepare(sql)?;
    Ok(q.query_map([key], read)?.collect::<rusqlite::Result<_>>()?)
}
pub(super) fn snapshot(db: &Connection, topic: &str) -> Result<Vec<Subscription>> {
    list(
        db,
        "SELECT arn,topic_arn,protocol,endpoint FROM aws_sns_subscriptions WHERE topic_arn=? ORDER BY arn",
        topic,
    )
}
pub(crate) fn list_subscriptions_by_topic(
    db: &Connection,
    topic: &str,
) -> Result<Vec<Subscription>> {
    get_topic(db, topic)?;
    snapshot(db, topic)
}
pub(crate) fn list_subscriptions(db: &Connection, region: &str) -> Result<Vec<Subscription>> {
    list(
        db,
        "SELECT arn,topic_arn,protocol,endpoint FROM aws_sns_subscriptions WHERE topic_arn IN (SELECT arn FROM aws_sns_topics WHERE region=?) ORDER BY arn",
        region,
    )
}
