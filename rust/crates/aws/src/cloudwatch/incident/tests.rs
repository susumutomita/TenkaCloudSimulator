use super::*;
use serde_json::json;
use std::{
    sync::atomic::{AtomicI64, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};

#[derive(Default)]
struct Fixture(AtomicI64);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed) as u8);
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
const PLAN: &str = "arn:aws:ssm-incidents::000000000000:response-plan/primary";
const ALARM: &str = "arn:aws:cloudwatch:us-east-1:000000000000:alarm:monitor";
fn seed(
    tx: &Transaction<'_>,
    service: &str,
    region: &str,
    kind: &str,
    id: &str,
    arn: &str,
    doc: Value,
) {
    tx.execute(
        "INSERT INTO aws_catalog_resources VALUES(?,?,?,'',?,?,?,?, '{}',0,1)",
        rusqlite::params![service, region, kind, id, id, arn, encode(&doc)],
    )
    .unwrap();
}
fn docs(tx: &Transaction<'_>, kind: &str) -> Vec<Value> {
    tx.prepare("SELECT document FROM aws_catalog_resources WHERE kind=? ORDER BY seq")
        .unwrap()
        .query_map([kind], |row| row.get::<_, String>(0))
        .unwrap()
        .map(|s| serde_json::from_str(&s.unwrap()).unwrap())
        .collect()
}
#[test]
fn attempts_survive_refusals_and_roll_back_with_alarm() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Fixture::default();
    tx.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    let start = |n| start_incident(&tx, &host, ALARM, PLAN, n).unwrap();
    start(0);
    seed(
        &tx,
        SERVICE,
        GLOBAL,
        "responsePlan",
        "primary",
        PLAN,
        json!({"incidentTemplate":{"title":"alert","impact":2}}),
    );
    start(1);
    start(50);
    let attempts = docs(&tx, "alarmAction");
    assert_eq!(
        attempts[0]["failure"],
        format!("The response plan {PLAN} does not exist.")
    );
    assert!(text(&attempts[1]["failure"]).contains("replication set"));
    assert!(text(&attempts[2]["failure"]).contains("at most 50"));
    seed(
        &tx,
        SERVICE,
        GLOBAL,
        "replicationSet",
        "set",
        "replication-set",
        json!({}),
    );
    start(0);
    start(1);
    let attempts = docs(&tx, "alarmAction");
    let incidents = docs(&tx, "incidentRecord");
    assert_eq!(incidents.len(), 1);
    assert_eq!(incidents[0]["incidentRecordSource"]["resourceArn"], ALARM);
    assert_eq!(attempts[3]["incidentRecordArn"], incidents[0]["arn"]);
    assert_eq!(attempts[4]["incidentRecordArn"], incidents[0]["arn"]);
    for _ in 0..100 {
        start(50);
    }
    assert_eq!(docs(&tx, "alarmAction").len(), 100);
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn stored_plan_engages_activated_contacts_and_publishes_once_per_topic() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Fixture::default();
    tx.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    let (topic, _) = sns::store::create_topic(&tx, &host, REGION, "alerts", "", false).unwrap();
    let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ssm-incidents.amazonaws.com"},"Action":"sns:Publish","Resource":topic.arn}]});
    tx.execute(
        "INSERT INTO aws_sns_notification_policies(topic_arn,policy) VALUES(?,?)",
        [&topic.arn, &encode(&policy)],
    )
    .unwrap();
    seed(
        &tx,
        SERVICE,
        GLOBAL,
        "replicationSet",
        "set",
        "replication-set",
        json!({}),
    );
    seed(
        &tx,
        SERVICE,
        GLOBAL,
        "responsePlan",
        "primary",
        PLAN,
        json!({
        "incidentTemplate":{"title":"Alert","impact":1,"dedupeString":"shared","notificationTargets":[{"snsTopicArn":topic.arn}]},
        "engagements":["person","person","absent"],"actions":[{"ssmAutomation":{"documentName":"Playbook"}}],
        "chatChannel":{"chatbotSns":[topic.arn,"missing"]}}),
    );
    seed(
        &tx,
        "ssm-contacts",
        REGION,
        "contact",
        "person",
        "person",
        json!({"Type":"PERSONAL","Plan":{"Stages":[{"DurationInMinutes":1,"Targets":[{"ChannelTargetInfo":{"ContactChannelId":"channel"}}]}]}}),
    );
    seed(
        &tx,
        "ssm-contacts",
        REGION,
        "contactChannel",
        "channel",
        "channel",
        json!({"ActivationStatus":"ACTIVATED","Type":"EMAIL","DeliveryAddress":{"SimpleAddress":"demo@example.invalid"}}),
    );
    start_incident(&tx, &host, ALARM, PLAN, 0).unwrap();
    start_incident(&tx, &host, "another", PLAN, 1).unwrap();
    assert_eq!(docs(&tx, "incidentRecord").len(), 1);
    assert_eq!(docs(&tx, "timelineEvent").len(), 3);
    assert_eq!(docs(&tx, "engagement").len(), 1);
    assert_eq!(docs(&tx, "page")[0]["simulatorChannel"], "channel");
    let notices = docs(&tx, "notification");
    assert_eq!(notices.len(), 2);
    assert_eq!(notices[0]["failure"], "");
    assert!(text(&notices[1]["failure"]).contains("NotFoundException"));
    let message: String = tx
        .query_row("SELECT id FROM aws_sns_messages", [], |r| r.get(0))
        .unwrap();
    assert_eq!(notices[0]["messageId"], message);
}

#[test]
fn refused_start_rewinds_sequence_but_storage_error_propagates() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Fixture::default();
    tx.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    seed(
        &tx,
        SERVICE,
        GLOBAL,
        "replicationSet",
        "set",
        "replication-set",
        json!({}),
    );
    seed(
        &tx,
        SERVICE,
        GLOBAL,
        "responsePlan",
        "primary",
        PLAN,
        json!({"incidentTemplate":{"title":"alert","impact":2,"summary":"x".repeat(65_300)}}),
    );
    start_incident(&tx, &host, ALARM, PLAN, 0).unwrap();
    assert!(docs(&tx, "incidentRecord").is_empty());
    assert!(text(&docs(&tx, "alarmAction")[0]["failure"]).contains("64 KiB"));
    assert_eq!(
        tx.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        2
    );

    tx.execute(
        "UPDATE aws_catalog_resources SET document='invalid' WHERE kind='responsePlan'",
        [],
    )
    .unwrap();
    assert!(start_incident(&tx, &host, ALARM, PLAN, 1).is_err());
    assert_eq!(docs(&tx, "alarmAction").len(), 1);
}
