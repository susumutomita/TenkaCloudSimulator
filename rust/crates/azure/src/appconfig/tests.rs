//! One test for each group of operations, through the handler.
use super::*;
use std::{cell::Cell, time::Duration};
use tenka_sim_core::Task;
use tenka_sim_rules::azure::SUBSCRIPTION;

const HOUR: i64 = 3_600_000;
const START: i64 = 1_800_000_000_000;

struct Clock {
    now: Cell<i64>,
    random: Cell<u64>,
}

impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.now.get()
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        for byte in bytes {
            let next = self.random.get().wrapping_mul(6_364_136_223_846_793_005);
            self.random.set(next.wrapping_add(1));
            *byte = (next >> 56) as u8;
        }
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}

struct Service {
    db: Connection,
    clock: Clock,
}

impl Service {
    fn new(document: &Value) -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        db.execute(
            "INSERT INTO azure_arm_resources VALUES('/rg/settings-1','',?,'',?,?,1,1)",
            [
                SUBSCRIPTION,
                &RESOURCE.to_lowercase(),
                &document.to_string(),
            ],
        )
        .unwrap();
        let clock = Clock {
            now: Cell::new(START),
            random: Cell::new(0),
        };
        Self { db, clock }
    }

    fn call(&mut self, subject: &str, request: &str, body: &str, header: &str) -> Reply {
        let (method, path) = request.split_once(' ').unwrap();
        let mark = if path.contains('?') { '&' } else { '?' };
        let mut request = Request::builder()
            .method(method)
            .uri(format!("/settings-1{path}{mark}api-version={VERSION}"))
            .header("host", "localhost")
            .header("content-type", "application/json");
        if let Some((name, value)) = header.split_once(": ") {
            request = request.header(name, value);
        }
        let request = request.body(body.into()).unwrap();
        handle(&mut self.db, &self.clock, subject, &request)
    }

    /// Call as the owner. The result is the entity tag and the body.
    fn want(&mut self, request: &str, body: &str, header: &str, status: u16) -> (String, Value) {
        let reply = self.call(&OWNER, request, body, header);
        let text = String::from_utf8_lossy(reply.body());
        assert_eq!(reply.status(), status, "{request} {header}: {text}");
        let etag = reply.headers().get("etag");
        (
            etag.map_or("", |v| v.to_str().unwrap()).into(),
            serde_json::from_str(&text).unwrap_or_default(),
        )
    }
}

fn open() -> Service {
    Service::new(&json!({"sku": {"name": "Standard"}}))
}

#[test]
fn a_store_answers_its_owner_and_only_as_its_settings_allow() {
    let closed = json!({"publicNetworkAccess": "Disabled"});
    let keyless = json!({"disableLocalAuth": true});
    for (properties, header, status) in [
        (json!({}), "authorization: HMAC-SHA256 x", 200),
        (closed, "", 403),
        (keyless.clone(), "authorization: hmac-sha256 x", 401),
        (keyless, "authorization: Bearer x", 200),
    ] {
        let mut s = Service::new(&json!({ "properties": properties }));
        s.want("GET /keys", "", header, status);
        // Nobody else learns whether a store or a route exists.
        let other = s.call("other", "GET /keys", "", "");
        let none = s.call("other", "POST /none", "", "");
        assert_eq!(
            (other.status(), none.status()),
            (403.try_into().unwrap(), other.status())
        );
        assert_eq!(other.body(), none.body());
    }
    let mut s = open();
    s.want("GET /none", "", "", 404);
    s.want("POST /keys", "", "", 405);
    s.want("GET /keys?key=a", "", "", 400);
    s.db.execute_batch("DROP TABLE azure_appconfig_snapshots")
        .unwrap();
    let (_, problem) = s.want("GET /kv/none", "", "", 500);
    assert_eq!(problem["title"], "Local storage operation failed");
}

#[test]
fn a_key_value_changes_on_conditions_and_keeps_its_past() {
    let mut s = open();
    let kv = "/kv/app%2Fcolor?label=prod";
    let (first, shown) = s.want(
        &format!("PUT {kv}"),
        r#"{"value":"<blue>"}"#,
        "if-none-match: *",
        200,
    );
    assert_eq!(
        (&shown["key"], &shown["label"]),
        (&json!("app/color"), &json!("prod"))
    );
    s.want(&format!("PUT {kv}"), "{}", "if-none-match: *", 412);
    s.want(
        &format!("GET {kv}"),
        "",
        &format!("if-none-match: {first}"),
        304,
    );
    // A clock that goes back does not reorder the history.
    s.clock.now.set(START - HOUR);
    let lock = "/locks/app%2Fcolor?label=prod";
    let (second, shown) = s.want(
        &format!("PUT {lock}"),
        "",
        &format!("if-match: {first}"),
        200,
    );
    assert_eq!(shown["last_modified"], "2027-01-15T08:00:00+00:00");
    assert_ne!(first, second);
    s.want(&format!("PUT {kv}"), "{}", "", 409);
    s.want(&format!("DELETE {kv}"), "", "", 409);
    s.clock.now.set(START + HOUR);
    s.want(&format!("DELETE {lock}"), "", "", 200);
    let (_, shown) = s.want(&format!("DELETE {kv}"), "", "", 200);
    assert_eq!(shown["value"], "<blue>");
    s.want(&format!("DELETE {kv}"), "", "", 204);
    for (at, status) in [("07:59:59", 404), ("08:00:00", 200), ("09:00:00", 404)] {
        let header = format!("accept-datetime: 2027-01-15T{at}Z");
        s.want(&format!("GET {kv}"), "", &header, status);
    }
    let (_, past) = s.want("GET /revisions?$select=locked", "", "", 200);
    assert_eq!(
        past["items"],
        json!([{"locked": false}, {"locked": true}, {"locked": false}])
    );
    s.clock.now.set(START + 31 * 24 * HOUR);
    let (_, past) = s.want("GET /revisions", "", "", 200);
    assert_eq!(past["items"], json!([]));
}

#[test]
fn lists_go_on_where_a_page_ended() {
    let mut s = open();
    for i in 0..101 {
        s.want(&format!("PUT /kv/k{i:03}?label=l{i:03}"), "", "", 200);
    }
    for (list, last) in [
        ("/keys", json!({"name": "k100"})),
        ("/labels", json!({"name": "l100"})),
        ("/kv?$select=key", json!({"key": "k100"})),
        ("/revisions?$select=key", json!({"key": "k000"})),
    ] {
        let (etag, page) = s.want(&format!("GET {list}"), "", "", 200);
        assert_eq!(page["items"].as_array().unwrap().len(), 100);
        let header = format!("if-none-match: {etag}");
        let same = s.call(&OWNER, &format!("GET {list}"), "", &header);
        let link = page["@nextLink"].as_str().unwrap();
        let next = format!("<{link}>; rel=\"next\"");
        assert_eq!(same.status(), 304);
        assert_eq!(same.headers()["link"], next);
        // The link has the version, which the fixture adds.
        let link = link.replace(&format!("&api-version={VERSION}"), "");
        let (_, rest) = s.want(&format!("GET {link}"), "", "", 200);
        assert_eq!(
            (&rest["items"], rest.get("@nextLink")),
            (&json!([last]), None)
        );
    }
    let ranged = s.call(&OWNER, "GET /revisions", "", "range: items=99-");
    assert_eq!(ranged.headers()["content-range"], "items 99-100/101");
    s.want("GET /revisions", "", "range: items=101-", 416);
}

#[test]
fn a_snapshot_keeps_its_items_until_its_time_is_over() {
    let mut s = open();
    for label in ["", "prod", "test"] {
        s.want(
            &format!("PUT /kv/color?label={label}"),
            &format!(r#"{{"value":"v-{label}"}}"#),
            "",
            200,
        );
    }
    let body =
        r#"{"filters":[{"key":"c*","label":"prod"},{"key":"color"}],"retention_period":3600}"#;
    let (_, made) = s.want("PUT /snapshots/s1", body, "", 201);
    assert_eq!(
        (&made["items_count"], &made["size"]),
        (&json!(1), &json!(7))
    );
    s.want("PUT /snapshots/s1", body, "", 409);
    s.want(
        "PUT /snapshots/s2",
        r#"{"filters":[{"key":"*","label":"*"}]}"#,
        "",
        400,
    );
    let (_, done) = s.want("GET /operations?snapshot=s1", "", "", 200);
    assert_eq!(done["status"], "Succeeded");
    s.want("DELETE /kv/color", "", "", 200);
    let (_, kept) = s.want("GET /kv?snapshot=s1", "", "", 200);
    assert_eq!(kept["items"][0]["value"], "v-");
    let (_, ended) = s.want("PATCH /snapshots/s1", r#"{"status":"archived"}"#, "", 200);
    assert_eq!(ended["expires"], "2027-01-15T09:00:00+00:00");
    s.clock.now.set(START + HOUR - 1);
    s.want("GET /snapshots/s1", "", "", 200);
    s.clock.now.set(START + HOUR);
    s.want("GET /snapshots/s1", "", "", 404);
    s.want("GET /snapshots", "", "", 200);
    let left: i64 =
        s.db.query_row(
            "SELECT count(*) FROM azure_appconfig_snapshot_items",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(left, 0);
}

#[test]
fn history_makes_room_and_content_does_not() {
    let mut s = open();
    let fill = |s: &Service, until: &str, count: i64, size: i64, name: &str| {
        s.db.execute(
            &format!(
                "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
                 INSERT INTO azure_appconfig_revisions(store,until,size,key,label,etag,locked,modified,tags)
                 SELECT '/rg/settings-1',{until},?2,?3||i,'',?3||i,0,{START},'{{}}' FROM n"
            ),
            rusqlite::params![count, size, name],
        )
        .unwrap();
    };
    fill(&s, &format!("{START}+i"), 5001, 1, "old");
    s.want("PUT /kv/color", "", "", 200);
    let history: i64 =
        s.db.query_row(
            "SELECT count(*) FROM azure_appconfig_revisions WHERE until IS NOT NULL",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(history, 5000);
    fill(&s, "NULL", 999, 1, "now");
    s.want("PUT /kv/more", "", "", 429);
    s.want("PUT /kv/color", "", "", 200);
    s.db.execute_batch(
        "UPDATE azure_appconfig_revisions SET size=10000,value=printf('%.9980c','v') WHERE until IS NULL",
    )
    .unwrap();
    let all = r#"{"filters":[{"key":"*"}]}"#;
    s.want("PUT /snapshots/large", all, "", 413);
}
