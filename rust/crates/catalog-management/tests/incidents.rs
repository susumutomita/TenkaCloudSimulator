//! What a comparison of two running processes cannot show of Incident Manager:
//! the passing of days, a full store and a platform that fails.
use http::Request;
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use std::cell::Cell;
use tenka_sim_aws_catalog::{
    attach::{Platform, fault, internal},
    authorize::Policy,
    dispatch::Dispatcher,
    generate::Entropy,
    load,
    rds::Runtime,
    route::Index,
    table::Tables,
    value::Failure,
};
use time::{Duration, OffsetDateTime};

const TOPIC: &str = "arn:aws:sns:us-east-1:000000000000:told";

struct Count(u8);
impl Entropy for Count {
    fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
        self.0 = self.0.wrapping_add(1);
        bytes.fill(self.0);
        Ok(())
    }
}
struct Caller(bool);
impl Policy for Caller {
    fn decide(&mut self, _: &str, _: &str, _: &str) -> Result<String, Failure> {
        Ok(if self.0 { "allowed" } else { "implicit-deny" }.into())
    }
}
/// An SNS that refuses every message, or fails.
#[derive(Default)]
struct Topics {
    broken: Cell<bool>,
}
impl Platform for Topics {
    fn announce(&self, _: &Transaction<'_>, _: &str, _: &str, _: &str) -> Result<String, Failure> {
        Err(if self.broken.get() {
            internal()
        } else {
            fault("unsupported", "", "No.")
        })
    }
}

struct Team {
    db: Connection,
    index: Index,
    entropy: Count,
    topics: Topics,
    now: OffsetDateTime,
    allowed: bool,
}
impl Team {
    fn new() -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
            .unwrap();
        let service = load("ssm-incidents")
            .unwrap()
            .with_service_checks()
            .attach(tenka_sim_catalog_management::hooks("ssm-incidents"))
            .unwrap();
        Self {
            db,
            index: Index::new(vec![service]).unwrap(),
            entropy: Count(0),
            topics: Topics::default(),
            now: OffsetDateTime::UNIX_EPOCH,
            allowed: true,
        }
    }

    fn send(&mut self, operation: &str, body: Value) -> (u16, Value) {
        let request = Request::post(format!("/{operation}"))
            .header("x-simulator-service", "ssm-incidents")
            .header("content-type", "application/json")
            .body(body.to_string().into_bytes())
            .unwrap();
        self.ask(&request)
    }

    fn get(&mut self, path: &str) -> Value {
        let request = Request::get(path)
            .header("x-simulator-service", "ssm-incidents")
            .body(Vec::new())
            .unwrap();
        let (status, body) = self.ask(&request);
        assert_eq!(status, 200, "{path}: {body}");
        body
    }

    fn ask(&mut self, request: &Request<Vec<u8>>) -> (u16, Value) {
        let dispatcher = Dispatcher {
            index: &self.index,
            regions: &["us-east-1".into()],
            default_principal: "practice",
        };
        let reply = dispatcher.serve(
            request,
            "rid",
            &mut Tables {
                rds: Runtime {
                    platform: Some(&self.topics),
                    ..Runtime::default()
                },
                quota: None,
                objects: None,
                db: &self.db,
                account: "000000000000",
                now: self.now,
                entropy: &mut self.entropy,
                policy: &mut Caller(self.allowed),
                audit: &mut |_, _| {},
            },
        );
        let body = serde_json::from_slice(reply.body()).unwrap_or(Value::Null);
        (reply.status().as_u16(), body)
    }

    fn done(&mut self, operation: &str, body: Value) -> Value {
        let (status, body) = self.send(operation, body);
        assert!(status < 300, "{operation}: {status} {body}");
        body
    }

    fn set(&mut self) -> Value {
        let request =
            json!({"regions": {"us-east-1": {}}, "clientToken": "token", "tags": {"team": "a"}});
        self.done("createReplicationSet", request)["arn"].clone()
    }

    fn incident(&mut self) -> Value {
        self.set();
        let template =
            json!({"title": "Down", "impact": 1, "notificationTargets": [{"snsTopicArn": TOPIC}]});
        let plan = json!({"name": "plan", "incidentTemplate": template});
        let plan = self.done("createResponsePlan", plan)["arn"].clone();
        self.done("startIncident", json!({"responsePlanArn": plan}))["incidentRecordArn"].clone()
    }

    fn rows(&self) -> Vec<(String, String, i64)> {
        self.db
            .prepare("SELECT kind,document,generation FROM aws_catalog_resources ORDER BY seq")
            .unwrap()
            .query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))
            .unwrap()
            .collect::<Result<_, _>>()
            .unwrap()
    }

    fn count(&self, kind: &str) -> usize {
        self.rows().iter().filter(|(of, ..)| of == kind).count()
    }
}

#[test]
fn a_region_leaves_the_set_a_day_after_it_was_added() {
    let mut team = Team::new();
    let set = team.set();
    let change = |action: &str, region: &str| json!({"arn": set, "actions": [{action: {"regionName": region}}]});
    team.now += Duration::HOUR;
    team.done(
        "updateReplicationSet",
        change("addRegionAction", "us-west-2"),
    );
    team.now += Duration::DAY - Duration::MILLISECOND;
    let leave = change("deleteRegionAction", "us-west-2");
    let (status, _) = team.send("updateReplicationSet", leave.clone());
    assert_eq!(status, 409);
    team.now += Duration::MILLISECOND;
    team.done("updateReplicationSet", leave);
    let (status, body) = team.send(
        "updateReplicationSet",
        change("deleteRegionAction", "us-east-1"),
    );
    assert_eq!(status, 400, "the last Region stays: {body}");
    // The token still names the changed set.
    assert_eq!(team.set(), set);
    assert_eq!(team.count("replicationSet"), 1);
}

#[test]
fn a_full_store_or_a_refused_caller_changes_nothing() {
    let mut team = Team::new();
    let incident = team.incident();
    team.db
        .execute(
            "INSERT INTO aws_catalog_resources VALUES('other','us-east-1','x','','x','x','x',printf('%.*c',33554432,' '),'{}',999,1)",
            [],
        )
        .unwrap();
    let before = team.rows();
    let sequence = |team: &Team| -> i64 {
        team.db
            .query_row("SELECT next FROM aws_catalog_sequence", [], |row| {
                row.get(0)
            })
            .unwrap()
    };
    let next = sequence(&team);
    let (status, body) = team.send(
        "updateIncidentRecord",
        json!({"arn": incident, "status": "RESOLVED"}),
    );
    assert!((400..500).contains(&status), "{status} {body}");
    team.allowed = false;
    for arn in [
        incident.clone(),
        json!(format!("{}x", incident.as_str().unwrap())),
    ] {
        assert_eq!(
            team.send("updateIncidentRecord", json!({"arn": arn, "impact": 2}))
                .0,
            403
        );
    }
    assert_eq!((team.rows(), sequence(&team)), (before, next));
}

#[test]
fn a_full_timeline_does_not_stop_an_update() {
    let mut team = Team::new();
    let incident = team.incident();
    team.db
        .execute(
            "WITH RECURSIVE events(n) AS (VALUES(2000) UNION ALL SELECT n+1 FROM events WHERE n<2998)
 INSERT INTO aws_catalog_resources SELECT service,region,kind,parent,n,n,arn||n,document,tags,n,1
 FROM aws_catalog_resources, events WHERE kind='timelineEvent'",
            [],
        )
        .unwrap();
    assert_eq!(team.count("timelineEvent"), 1000);
    team.done(
        "updateIncidentRecord",
        json!({"arn": incident, "status": "RESOLVED"}),
    );
    assert_eq!(team.count("timelineEvent"), 1000);
    let path = format!("/getIncidentRecord?arn={}", incident.as_str().unwrap());
    assert_eq!(team.get(&path)["incidentRecord"]["status"], "RESOLVED");
}

#[test]
fn a_refused_message_is_kept_and_a_failure_undoes_the_update() {
    let mut team = Team::new();
    let incident = team.incident();
    for impact in 0..100 {
        let update = json!({"arn": incident, "impact": impact % 5 + 1});
        team.done("updateIncidentRecord", update);
    }
    let kept = |team: &Team| -> Vec<Value> {
        let rows = team.rows().into_iter();
        rows.filter(|(kind, ..)| kind == "notification")
            .map(|(_, document, _)| serde_json::from_str(&document).unwrap())
            .collect()
    };
    let notices = kept(&team);
    assert_eq!(notices.len(), 100, "the attempt of the start is gone");
    assert!(notices.iter().all(|notice| notice["failure"] == "No."
        && notice["topicArn"] == TOPIC
        && notice["event"] == "Incident updated"));
    team.topics.broken.set(true);
    let before = team.rows();
    let update = json!({"arn": incident, "title": "Lost"});
    assert_eq!(team.send("updateIncidentRecord", update).0, 500);
    assert_eq!(team.rows(), before);
}
