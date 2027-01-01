//! The deliveries with a clock that the test moves, and with destinations that
//! it answers for.
use super::worker::{to_function, to_workflow};
use super::*;
use crate::OWNER;
use crate::front::{Fault, exhausted};
use crate::jobs::{Next, Work};
use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, AtomicI64, AtomicUsize, Ordering::SeqCst};
use std::time::Duration;
use tenka_sim_core::Task;

const PARENT: &str = "projects/tenkacloud-local/locations/us";
const FINALIZED: &str = "google.cloud.storage.object.v1.finalized";

struct Clock(AtomicI64);

impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0.load(SeqCst)
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(7);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        Box::pin(std::future::pending())
    }
    fn spawn(&self, _: Task) {}
    fn log(&self, _: &str) {}
}

struct Fixture {
    db: Mutex<Connection>,
    host: Clock,
    closing: AtomicBool,
}

impl Fixture {
    fn new() -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        db.execute_batch(
            "INSERT INTO gcp_storage_projects VALUES('local','tenkacloud-local','100000000001');
             INSERT INTO gcp_storage_buckets VALUES('local','uploads','tenkacloud-local','US','');
             INSERT INTO gcp_workflows(project,location,id,description,labels,log_level,history_level,revision,created,updated)
             VALUES('tenkacloud-local','us-central1','greet','','null','','',1,'','');",
        )
        .unwrap();
        // The SQL triggers take the time of SQLite.
        let now = "SELECT CAST(strftime('%s','now') AS INTEGER)*1000";
        let now = db.query_row(now, [], |r| r.get(0)).unwrap();
        Self {
            db: Mutex::new(db),
            host: Clock(AtomicI64::new(now)),
            closing: AtomicBool::new(false),
        }
    }
    fn later(&self, seconds: i64) {
        self.host.0.fetch_add(seconds * 1000, SeqCst);
    }
    fn sql(&self, text: &str) {
        self.db.lock().unwrap().execute_batch(text).unwrap();
    }
    fn number(&self, text: &str) -> i64 {
        let db = self.db.lock().unwrap();
        db.query_row(text, [], |r| r.get(0)).unwrap()
    }
    fn waiting(&self) -> i64 {
        self.number("SELECT COUNT(*) FROM gcp_eventarc_deliveries")
    }
    fn upload(&self, name: &str) {
        self.sql(&format!(
            "INSERT INTO gcp_storage_objects VALUES('local','uploads','{name}','x','text/plain','{{}}',(SELECT COUNT(*)+1 FROM gcp_storage_objects),'c','m','made','changed',1)"
        ));
    }
    fn call(&self, method: &str, path: &str, body: Value) -> Value {
        let request = Request::builder()
            .method(method)
            .uri(format!("{}{path}", SERVICE.prefix))
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into()
            })
            .unwrap();
        let reply = handle(&mut self.db.lock().unwrap(), &self.host, &OWNER, &request);
        serde_json::from_slice(reply.body()).unwrap()
    }
    fn create(&self, id: &str, kind: &str) {
        let body = json!({
            "eventFilters": [{"attribute": "type", "value": kind}, {"attribute": "bucket", "value": "uploads"}],
            "destination": {"workflow": "projects/tenkacloud-local/locations/us-central1/workflows/greet"},
        });
        let reply = self.call("POST", &format!("{PARENT}/triggers?triggerId={id}"), body);
        assert_eq!(reply["done"], true, "{reply}");
    }
    /// The condition of a trigger, without the number of the event.
    fn condition(&self, name: &str, which: &str) -> String {
        let condition = &self.call("GET", name, Value::Null)["conditions"][which];
        format!("{} {}", condition["code"], condition["message"])
    }
    fn bind(&self, once: bool) -> String {
        let binding = Binding {
            location: "us",
            bucket: "uploads",
            kind: FINALIZED,
            at: "us-central1",
            function: "seen",
            once,
        };
        crate::jobs::transact(&self.db, |tx| {
            unbind(tx, "us-central1", "seen")?;
            bind(tx, &self.host, &binding)
        })
        .unwrap()
    }
    fn work<T>(&self, step: impl FnOnce(&Work<'_>) -> T) -> T {
        step(&Work {
            db: &self.db,
            host: &self.host,
            closing: &|| self.closing.load(SeqCst),
            #[cfg(feature = "python")]
            python: &|| None,
        })
    }
}

#[test]
fn a_change_of_an_object_starts_a_workflow_with_the_event() {
    let f = Fixture::new();
    let started = Mutex::new(Vec::new());
    let start = |_: &Transaction<'_>, _: &dyn Host, at: &str, id: &str, event: &str| {
        started.lock().unwrap().push(format!("{at} {id} {event}"));
        Ok(())
    };
    let step = || f.work(|work| to_workflow(work, start)).unwrap();
    assert_eq!(step(), Next::Bell, "there is no trigger");
    f.create("made", FINALIZED);
    f.create("gone", "google.cloud.storage.object.v1.deleted");
    assert_eq!(step(), Next::In(Duration::from_millis(500)));
    f.upload("a/b é.txt");
    f.sql("UPDATE gcp_storage_objects SET data='three', generation=2, metadata='{\"k\":\"v\"}'");
    f.sql("UPDATE gcp_storage_objects SET metageneration=2");
    while step() == Next::Step {}
    assert_eq!(f.waiting(), 0);
    let started = started.into_inner().unwrap();
    assert_eq!(started.len(), 3);
    let time = started[0].split("\"time\":\"").nth(1).unwrap();
    let time = time.split('"').next().unwrap();
    assert_eq!(
        started[0],
        format!(
            r#"us-central1 greet {{"data":{{"bucket":"uploads","contentType":"text/plain","crc32c":"c","generation":"1","id":"uploads/a/b é.txt/1","kind":"storage#object","md5Hash":"m","metageneration":"1","name":"a/b é.txt","size":"1","storageClass":"STANDARD","timeCreated":"made","updated":"changed"}},"datacontenttype":"application/json","id":"1","source":"//storage.googleapis.com/projects/_/buckets/uploads","specversion":"1.0","subject":"objects/a/b é.txt","time":"{time}","type":"{FINALIZED}","bucket":"uploads"}}"#
        )
    );
    assert!(started[1].contains(r#""timeDeleted":"2"#), "{}", started[1]);
    assert!(started[2].contains(r#""metadata":{"k":"v"}"#));
    let binary = Event::read(
        1,
        FINALIZED.into(),
        "b".into(),
        r#"{"name":"a/b é%","metadata":"null"}"#,
        "t".into(),
    );
    assert!(binary.is_err(), "metadata is a map");
    let event = Event::read(
        1,
        FINALIZED.into(),
        "b".into(),
        r#"{"name":"a/b é%","metadata":"{}"}"#,
        "t".into(),
    );
    let subject = (
        "Ce-Subject".to_owned(),
        "objects/a/b%20%C3%A9%25".to_owned(),
    );
    assert!(event.unwrap().headers().contains(&subject));
}

#[test]
fn a_refused_start_is_repeated_and_leaves_nothing_of_its_own() {
    let f = Fixture::new();
    f.create("made", FINALIZED);
    f.upload("a");
    let refused = |work: &Work<'_>| {
        to_workflow(work, |tx, _, _, _, _| {
            tx.execute("DELETE FROM gcp_workflows", [])?;
            Err(exhausted("too many"))
        })
    };
    for delay in [10, 20, 40, 80, 160, 320, 600, 600] {
        assert_eq!(f.work(refused).unwrap(), Next::Step);
        assert_ne!(f.work(refused).unwrap(), Next::Step, "it is not due");
        assert_eq!(f.number("SELECT COUNT(*) FROM gcp_workflows"), 1);
        f.later(delay);
    }
    let name = format!("{PARENT}/triggers/made");
    let condition = f.condition(&name, "delivery");
    assert!(
        condition.starts_with("\"RESOURCE_EXHAUSTED\" \"Event 1 is delivered again at 2"),
        "{condition}"
    );
    f.later(24 * 3600 - 2000);
    f.work(refused).unwrap();
    let condition = f.condition(&name, "delivery");
    assert!(
        condition.ends_with("\"Event 1 was not delivered in 24 hours: too many\""),
        "{condition}"
    );
    assert_eq!(f.waiting(), 0);
    // A failure of the simulator is no refusal: the event keeps its place.
    f.upload("b");
    let broken = |work: &Work<'_>| to_workflow(work, |_, _, _, _, _| Err("broken".into()));
    assert!(matches!(f.work(broken), Err(Fault::Internal(_))));
    assert_eq!(f.number("SELECT attempts FROM gcp_eventarc_deliveries"), 0);
}

#[test]
fn a_function_without_retries_is_called_once() {
    let f = Fixture::new();
    let name = f.bind(true);
    let calls = AtomicUsize::new(0);
    let step = |how: &Outcome, stop: bool| {
        let call = |_: &crate::jobs::Call<'_>, at: &str, function: &str, _: &Event| {
            assert_eq!((at, function), ("us-central1", "seen"));
            calls.fetch_add(1, SeqCst);
            f.closing.store(stop, SeqCst);
            how.clone()
        };
        let next = f.work(|work| to_function(work, call)).unwrap();
        f.closing.store(false, SeqCst);
        next
    };
    let failed = Outcome::Failed {
        code: "UNKNOWN".into(),
        problem: "500".into(),
    };
    // One that had no time, and one that stopped with the process, is called again.
    f.upload("busy");
    step(&Outcome::Busy, false);
    f.later(5);
    step(&failed, true);
    f.later(5);
    assert_eq!((calls.load(SeqCst), f.waiting()), (2, 1));
    assert_eq!(f.condition(&name, "delivery"), "null null");
    step(&failed, false);
    assert_eq!(
        f.condition(&name, "delivery"),
        "\"UNKNOWN\" \"Event 1 was not delivered: 500\""
    );
    // An answer before the stop counts.
    f.upload("taken");
    step(&Outcome::Taken, true);
    assert_eq!((calls.load(SeqCst), f.waiting()), (4, 0));
    assert_eq!(f.condition(&name, "delivery"), "null null");
    // A crash during the only attempt does not repeat it.
    f.upload("crash");
    f.sql("UPDATE gcp_eventarc_deliveries SET attempts=1");
    step(&failed, false);
    assert_eq!((calls.load(SeqCst), f.waiting()), (4, 0));
    assert!(f.condition(&name, "delivery").starts_with("\"ABORTED\""));
    // An event that cannot be read does not hold up the next one.
    f.upload("damaged");
    f.sql("UPDATE gcp_eventarc_deliveries SET object='{'");
    f.upload("next");
    assert_eq!(step(&failed, false), Next::Step);
    assert_eq!((calls.load(SeqCst), f.waiting()), (4, 1));
    assert!(
        f.condition(&name, "delivery")
            .contains("cannot read the stored event")
    );
    // Nor does one that waited too long while the simulator was off.
    f.later(25 * 3600);
    step(&failed, false);
    assert_eq!((calls.load(SeqCst), f.waiting()), (4, 0));
    assert!(
        f.condition(&name, "delivery")
            .contains("older than 24 hours")
    );
}

/// The last place goes to one of two triggers, and the object is stored all the same.
#[test]
fn events_without_room_are_counted() {
    let f = Fixture::new();
    f.create("made", FINALIZED);
    f.create("second", FINALIZED);
    f.sql(
        "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<999)
         INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT 2,'','','','','' FROM n",
    );
    for name in ["a", "b", "c"] {
        f.upload(name);
    }
    assert_eq!(f.waiting(), 1000);
    for (id, lost) in [("made", 2), ("second", 3)] {
        assert_eq!(
            f.condition(&format!("{PARENT}/triggers/{id}"), "queue"),
            format!(
                "\"RESOURCE_EXHAUSTED\" \"{lost} events were lost because 1000 deliveries waited, as many as the simulator keeps.\""
            )
        );
    }
}
