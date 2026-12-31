use super::*;
use serde_json::json;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

const REGION: &str = "us-east-1";
#[test]
fn preserves_history_until_topic_deletion() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Fixture::default();
    let (topic, created) = create_topic(&tx, &host, REGION, "lab", "first", false)?;
    assert!(created);
    assert_eq!(
        create_topic(&tx, &host, REGION, "lab", "ignored", true)?,
        (topic.clone(), false)
    );
    assert_eq!(list_topics(&tx, REGION)?, std::slice::from_ref(&topic));
    assert!(list_topics(&tx, "eu-west-1")?.is_empty());
    let sub = subscribe(&tx, &host, &topic, "email", "demo@example.invalid")?;
    assert_eq!(get_subscription(&tx, &sub.arn)?, sub);
    assert_eq!(
        subscribe(&tx, &host, &topic, "email", "demo@example.invalid")?,
        sub
    );
    assert_eq!(
        retained_subscription(&tx, &sub.arn, &topic.arn, REGION)?,
        sub
    );
    assert!(retained_subscription(&tx, &sub.arn, &topic.arn, "eu-west-1").is_err());
    assert_eq!(
        list_subscriptions(&tx, REGION)?,
        list_subscriptions_by_topic(&tx, &topic.arn)?
    );
    tx.execute("INSERT INTO aws_catalog_resources VALUES('chatbot','','demo','','demo','demo','arn:aws:chatbot::000000000000:chat-configuration/slack-channel/demo',?,'{}',1,1)",[json!({"SnsTopicArns":[topic.arn]}).to_string()])?;
    for i in 0..201 {
        let id = format!("test{i:03}");
        assert_eq!(
            publish_with_id(&tx, &host, &topic, &id, "body", "subject")?,
            (id, 1)
        );
    }
    assert_eq!(
        count(&tx, "SELECT count(*) FROM aws_chatbot_deliveries", [])?,
        100
    );
    assert_eq!(
        count(&tx, "SELECT dropped FROM aws_chatbot_sink_state", [])?,
        101
    );
    unsubscribe(&tx, &sub.arn)?;
    assert_eq!(
        unsubscribe(&tx, &sub.arn).unwrap_err().0,
        "NotFoundException"
    );
    assert_eq!(delivery_count(&tx, &sub.arn)?, 201);
    check(&tx)?;
    tx.execute_batch("SAVEPOINT ignored;CREATE TRIGGER ignored BEFORE DELETE ON aws_sns_deliveries BEGIN SELECT RAISE(IGNORE); END")?;
    assert!(delete_topic(&tx, &topic.arn).is_err());
    tx.execute_batch("ROLLBACK TO ignored; RELEASE ignored")?;
    delete_topic(&tx, &topic.arn)?;
    delete_topic(&tx, &topic.arn)?;
    assert_eq!(delivery_count(&tx, &sub.arn)?, 0);
    assert!(list_messages(&tx, &topic.arn)?.is_empty());
    check(&tx)?;
    tx.execute(
        "INSERT INTO aws_sns_deliveries VALUES('orphan','removed')",
        [],
    )?;
    assert!(check(&tx).is_err());
    Ok(())
}

#[test]
fn fanout_preflights_every_queue_and_rolls_back_late_failures() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction()?;
    let (topic, _) = create_topic(&tx, &host, REGION, "events", "", false)?;
    for name in ["first", "second"] {
        let endpoint = format!("arn:aws:sqs:{REGION}:000000000000:{name}");
        assert_eq!(
            subscribe_queue(&tx, &host, &topic, &endpoint)
                .unwrap_err()
                .0,
            "NotFoundException"
        );
        tx.execute(
            "INSERT INTO aws_sqs_queues VALUES(?,?,0,30,5,600)",
            [REGION, name],
        )?;
        subscribe_queue(&tx, &host, &topic, &endpoint)?;
    }
    let mut calls = vec![];
    assert!(
        publish_queues(&tx, &host, &topic, "body", "", &mut |arn| {
            calls.push(arn.to_string());
            checked(!arn.ends_with(":second"))
        })
        .is_err()
    );
    assert_eq!(calls.len(), 2);
    assert!(list_messages(&tx, &topic.arn)?.is_empty());
    tx.commit()?;
    db.execute_batch("CREATE TRIGGER changed AFTER INSERT ON aws_sqs_messages WHEN NEW.queue='second' BEGIN UPDATE aws_sqs_messages SET body='changed' WHERE queue='first'; END")?;
    {
        let tx = db.transaction()?;
        assert!(publish_queues(&tx, &host, &topic, "body", "", &mut |_| Ok(())).is_err());
    }
    assert!(list_messages(&db, &topic.arn)?.is_empty());
    assert_eq!(count(&db, "SELECT count(*) FROM aws_sqs_messages", [])?, 0);
    db.execute_batch("DROP TRIGGER changed")?;
    let tx = db.transaction()?;
    let id = publish_queues(&tx, &host, &topic, "body", "subject", &mut |_| Ok(()))?;
    tx.commit()?;
    let messages = list_messages(&db, &topic.arn)?;
    assert_eq!(messages.len(), 1);
    assert_eq!(messages[0].id, id);
    let body = json!({"Message":"body","MessageId":id,"Subject":"subject","Timestamp":"2023-11-14T22:13:20.000Z","TopicArn":topic.arn,"Type":"Notification"});
    assert_eq!(
        count(
            &db,
            "SELECT count(*) FROM aws_sqs_messages WHERE body=? AND visible=sent+5 AND attributes='null'",
            [body.to_string()]
        )?,
        2
    );
    Ok(())
}
