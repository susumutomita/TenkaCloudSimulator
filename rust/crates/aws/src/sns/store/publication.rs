use super::*;

#[derive(Debug, Clone, PartialEq)]
pub struct Message {
    pub id: String,
    pub topic_arn: String,
    pub message: String,
    pub subject: String,
    pub published_at: f64,
}
pub(super) fn usage(db: &Connection) -> Result<(i64, i64)> {
    Ok(db.query_row("SELECT count(*),coalesce(sum(length(CAST(message AS BLOB))+length(CAST(subject AS BLOB))),0) FROM aws_sns_messages",[],|r|Ok((r.get(0)?,r.get(1)?)))?)
}

pub(super) fn verify_message(
    tx: &Transaction<'_>,
    topic: &Topic,
    id: &str,
    message: &str,
    subject: &str,
) -> Result<()> {
    expect_count(
        tx,
        1,
        "SELECT count(*) FROM aws_sns_messages WHERE id=? AND topic_arn=? AND message=? AND subject=?",
        params![id, topic.arn, message, subject],
    )
}

pub(crate) fn publish_with_id(
    tx: &Transaction<'_>,
    host: &dyn Host,
    topic: &Topic,
    id: &str,
    message: &str,
    subject: &str,
) -> Result<(String, i64)> {
    if require(tx, &topic.arn)? {
        return Err(invalid("FIFO publication is unsupported."));
    }
    let (messages, bytes) = usage(tx)?;
    let deliveries = count(tx, "SELECT count(*) FROM aws_sns_deliveries", [])?;
    let n = count(
        tx,
        "SELECT count(*) FROM aws_sns_subscriptions WHERE topic_arn=?",
        [&topic.arn],
    )?;
    if messages >= MESSAGES
        || bytes > BYTES - message.len() as i64 - subject.len() as i64
        || deliveries > DELIVERIES - n
    {
        return Err(limit(
            "Simulator SNS message, byte or delivery limit reached.",
        ));
    }
    checked(
        tx.execute(
            "INSERT INTO aws_sns_messages VALUES(?,?,?,?,?)",
            params![id, topic.arn, message, subject, now(host)],
        )? == 1,
    )?;
    checked(tx.execute("INSERT INTO aws_sns_deliveries(message_id,subscription_arn) SELECT ?,arn FROM aws_sns_subscriptions WHERE topic_arn=?",params![id,topic.arn])? as i64==n)?;
    verify_message(tx, topic, id, message, subject)?;
    expect_count(
        tx,
        n,
        "SELECT count(*) FROM aws_sns_deliveries WHERE message_id=?",
        [id],
    )?;
    expect_count(
        tx,
        n,
        "SELECT count(*) FROM aws_sns_deliveries d JOIN aws_sns_subscriptions s ON d.subscription_arn=s.arn WHERE d.message_id=? AND s.topic_arn=?",
        params![id, topic.arn],
    )?;
    chatbot(tx, &topic.arn, id)?;
    require(tx, &topic.arn)?;
    Ok((id.into(), n))
}

// The local chat notification sink keeps the newest 100 entries for each
// matching configuration. It never connects to any chat service.
fn chatbot(tx: &Transaction<'_>, topic: &str, id: &str) -> Result<()> {
    if count(
        tx,
        "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('aws_chatbot_deliveries','aws_catalog_resources','aws_sns_messages')",
        [],
    )? != 3
    {
        return Ok(());
    }
    let added=tx.execute("INSERT INTO aws_chatbot_deliveries(config_arn,message_id,topic_arn,subject,message,published)
 SELECT r.arn,m.id,m.topic_arn,m.subject,m.message,m.published
 FROM aws_catalog_resources r JOIN aws_sns_messages m ON m.id=? AND m.topic_arn=?
 WHERE r.service='chatbot' AND r.arn LIKE '%:chat-configuration/%'
 AND EXISTS(SELECT 1 FROM json_each(r.document, '$.SnsTopicArns') t WHERE t.value=?)
 ORDER BY r.seq",[id,topic,topic])?;
    if added == 0 {
        return Ok(());
    }
    tx.execute("INSERT INTO aws_chatbot_sink_state(config_arn,dropped)
 SELECT d.config_arn,count(*) FROM aws_chatbot_deliveries d
 WHERE d.config_arn IN (SELECT config_arn FROM aws_chatbot_deliveries WHERE message_id=?)
 AND d.seq NOT IN (SELECT k.seq FROM aws_chatbot_deliveries k WHERE k.config_arn=d.config_arn ORDER BY k.seq DESC LIMIT 100)
 GROUP BY d.config_arn ON CONFLICT(config_arn) DO UPDATE SET dropped=dropped+excluded.dropped",[id])?;
    tx.execute("DELETE FROM aws_chatbot_deliveries
 WHERE config_arn IN (SELECT config_arn FROM aws_chatbot_deliveries WHERE message_id=?)
 AND seq NOT IN (SELECT k.seq FROM aws_chatbot_deliveries k WHERE k.config_arn=aws_chatbot_deliveries.config_arn ORDER BY k.seq DESC LIMIT 100)",[id])?;
    if count(
        tx,
        "SELECT coalesce(sum(length(CAST(message AS BLOB))+length(CAST(subject AS BLOB))),0) FROM aws_chatbot_deliveries",
        [],
    )? > 64 << 20
    {
        return Err(limit("Simulator chat notification byte limit reached."));
    }
    Ok(())
}

pub fn list_messages(db: &Connection, topic_arn: &str) -> Result<Vec<Message>> {
    let mut q=db.prepare("SELECT id,topic_arn,message,subject,published FROM aws_sns_messages WHERE topic_arn=? ORDER BY published,id")?;
    Ok(q.query_map([topic_arn], |r| {
        Ok(Message {
            id: r.get(0)?,
            topic_arn: r.get(1)?,
            message: r.get(2)?,
            subject: r.get(3)?,
            published_at: r.get(4)?,
        })
    })?
    .collect::<rusqlite::Result<_>>()?)
}
pub fn delivery_count(db: &Connection, subscription_arn: &str) -> Result<i64> {
    count(
        db,
        "SELECT count(*) FROM aws_sns_deliveries WHERE subscription_arn=?",
        [subscription_arn],
    )
}
