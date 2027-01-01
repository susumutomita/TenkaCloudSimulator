//! The requests of a team against one database. Bytes are written as {text}.
use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
use std::sync::atomic::{AtomicI64, Ordering};
use std::time::Duration;
use tenka_sim_core::Task;
use tenka_sim_rules::gcp::bigtable::row::Span;

struct Clock(AtomicI64);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0.load(Ordering::Relaxed)
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        static NEXT: AtomicI64 = AtomicI64::new(0);
        let n = NEXT.fetch_add(1, Ordering::Relaxed).to_le_bytes();
        bytes
            .iter_mut()
            .zip(n.iter().cycle())
            .for_each(|(b, n)| *b = *n);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, line: &str) {
        panic!("{line}")
    }
}

/// Writes each {text} as base64. JSON objects hold quotes or colons.
fn encoded(text: &str) -> String {
    let bytes = regex::Regex::new(r#"\{([^{}":]+)\}"#).unwrap();
    let found = bytes.replace_all(text, |found: &regex::Captures<'_>| {
        // A character up to U+00FF is one byte.
        STANDARD.encode(found[1].chars().map(|c| c as u8).collect::<Vec<_>>())
    });
    found.into_owned()
}

struct Team {
    db: Connection,
    clock: Clock,
    subject: &'static str,
}

const ORDERS: &str = "projects/tenkacloud-local/instances/orders-1";

impl Team {
    fn new() -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.pragma_update(None, "foreign_keys", true).unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        Self {
            db,
            clock: Clock(AtomicI64::new(1_800_000_000_000)),
            subject: "simulator-admin",
        }
    }

    /// A team with an instance and the table events.
    fn with_tables() -> Self {
        let mut team = Self::new();
        team.steps(&[
            ("POST ~/instances", CREATE, 200, ""),
            (
                "POST @/tables",
                r#"{"tableId":"events","table":{"columnFamilies":{"f":{},"g":{}}}}"#,
                200,
                "",
            ),
        ]);
        team
    }

    /// Sends a request. In the path ~ is the project, @ the instance orders-1
    /// and data: a method of the rows of its table events.
    fn call(&mut self, request: &str, body: &str) -> (u16, String) {
        let (method, path) = request.split_once(' ').unwrap();
        let path = match path.strip_prefix("data:") {
            Some(verb) => format!("{DATA}{ORDERS}/tables/events:{verb}"),
            None => format!("{ADMIN}{path}")
                .replace('~', "projects/tenkacloud-local")
                .replace('@', ORDERS),
        };
        let request = Request::builder()
            .method(method)
            .uri(path)
            .header("Content-Type", "application/json")
            .body(encoded(body).into_bytes())
            .unwrap();
        let answer = handle(&mut self.db, &self.clock, self.subject, &request);
        let status = answer.status().as_u16();
        (status, String::from_utf8(answer.into_body()).unwrap())
    }

    /// Sends a request. The answer must have the parts in their order.
    fn expect(&mut self, request: &str, body: &str, code: u16, parts: &[&str]) -> String {
        let (status, answer) = self.call(request, body);
        assert_eq!(status, code, "{request} {body}: {answer}");
        let mut rest = answer.as_str();
        for part in parts {
            let part = encoded(part);
            let Some((_, after)) = rest.split_once(&part) else {
                panic!("{request} {body}: {part} is not at its place in {answer}");
            };
            rest = after;
        }
        answer
    }

    fn steps(&mut self, all: &[(&str, &str, u16, &str)]) {
        for (request, body, code, part) in all {
            self.expect(request, body, *code, &[part]);
        }
    }
}

const CREATE: &str = r#"{"instanceId":"orders-1","instance":{"displayName":"Orders"},"clusters":{"orders-c1":{"location":"projects/tenkacloud-local/locations/us-central1-a","serveNodes":1}}}"#;

fn set(family: &str, column: &str, stamp: &str, value: &str) -> String {
    format!(
        r#"{{"setCell":{{"familyName":"{family}","columnQualifier":"{{{column}}}","timestampMicros":"{stamp}","value":"{{{value}}}"}}}}"#
    )
}

/// One table from its instance to its deletion.
#[test]
#[rustfmt::skip]
fn rows_live_in_tables() {
    let mut team = Team::new();
    team.subject = "other";
    team.steps(&[
        ("POST ~/instances", CREATE, 403, "bigtable.instances.create"),
        // The table is not looked for.
        ("POST data:readRows", "{}", 403, "bigtable.tables.readRows"),
    ]);
    team.subject = "simulator-admin";
    let parts = [r#""done":true"#, r#""metadata""#, r#""name":""#];
    let operation = team.expect("POST ~/instances", CREATE, 200, &parts);
    let operation: Value = serde_json::from_str(&operation).unwrap();
    let name = format!("GET {}", operation["name"].as_str().unwrap());
    team.expect(&name, "", 200, &[r#""state":"READY""#]);
    team.expect(
        "PATCH @/appProfiles/default?updateMask=description",
        r#"{"description":"d"}"#,
        200,
        &[
            "UpdateAppProfileMetadata",
            r#""allowTransactionalWrites":true"#,
        ],
    );
    team.expect(
        "POST @/tables",
        r#"{"tableId":"events","table":{"deletionProtection":true,"columnFamilies":{"keep":{},"last":{"gcRule":{"union":{"rules":[{"maxNumVersions":2},{"maxAge":"60s"}]}}}}}}"#,
        200,
        &[r#""maxAge":"60s""#],
    );

    // Rows are in the order of their bytes, cells newest first, and the rule of
    // the family "last" hides the third version.
    let mutations = [
        set("last", "q", "1799999998000000", "v1"),
        set("last", "q", "1799999999000000", "v2"),
        set("last", "q", "-1", "v3"),
    ];
    let body = format!(
        r#"{{"rowKey":"{{b}}","mutations":[{}]}}"#,
        mutations.join(",")
    );
    team.expect("POST data:mutateRow", &body, 200, &[]);
    let body = format!(
        r#"{{"entries":[{{"rowKey":"{{{}}}","mutations":[{}]}},{{"rowKey":"{{a}}","mutations":[{},{}]}},{{"rowKey":"{{B}}","mutations":[{}]}}]}}"#,
        '\u{ff}',
        set("keep", "q", "1000", "z"),
        set("keep", "q", "1000", "x"),
        set("gone", "q", "1000", "x"),
        set("keep", "q", "0", "y\n"),
    );
    let statuses = [
        r#""status":{"code":0}"#,
        r#""code":5"#,
        r#""status":{"code":0}"#,
    ];
    team.expect("POST data:mutateRows", &body, 200, &statuses);
    let all = team.expect("POST data:readRows", "{}", 200, &[]);
    let all: Value = serde_json::from_str(&all).unwrap();
    let text = |value: &Value| {
        let bytes = STANDARD.decode(value.as_str().unwrap_or_default()).unwrap();
        bytes.into_iter().map(char::from).collect::<String>()
    };
    let rows: Vec<(String, Vec<String>)> = all
        .as_array()
        .unwrap()
        .iter()
        .map(|row| {
            let chunks = row["chunks"].as_array().unwrap();
            assert_eq!(chunks.last().unwrap()["commitRow"], true);
            let values = chunks.iter().map(|chunk| text(&chunk["value"])).collect();
            (text(&chunks[0]["rowKey"]), values)
        })
        .collect();
    let row = |key: &str, values: &[&str]| {
        (
            key.to_owned(),
            values.iter().map(|v| (*v).to_owned()).collect::<Vec<_>>(),
        )
    };
    assert_eq!(
        rows,
        [
            row("B", &["y\n"]),
            row("b", &["v3", "v2"]),
            row("\u{ff}", &["z"])
        ]
    );

    // A condition and a counter change one row at once.
    let check = format!(
        r#"{{"rowKey":"{{b}}","predicateFilter":{{"valueRegexFilter":"{{v3}}"}},"trueMutations":[{{"deleteFromFamily":{{"familyName":"last"}}}},{}]}}"#,
        set("keep", "q", "1000", "new")
    );
    team.steps(&[
        ("POST data:checkAndMutateRow", &check, 200, r#""predicateMatched":true"#),
        ("POST data:checkAndMutateRow", &check, 200, r#""predicateMatched":false"#),
        // An empty value is a value, and no counter.
        ("POST data:readModifyWriteRow", r#"{"rowKey":"{b}","rules":[{"familyName":"last","columnQualifier":"","appendValue":""},{"familyName":"last","columnQualifier":"","incrementAmount":"1"}]}"#, 400, "FAILED_PRECONDITION"),
    ]);
    let three = "\"value\":\"{\0\0\0\0\0\0\0\u{3}}\"";
    team.expect(
        "POST data:readModifyWriteRow",
        r#"{"rowKey":"{b}","rules":[{"familyName":"last","columnQualifier":"","incrementAmount":"5"},{"familyName":"last","columnQualifier":"","incrementAmount":"-2"}]}"#,
        200,
        &[r#""timestampMicros":"1800000000000000""#, three],
    );

    // The counter is garbage once its rule says so.
    let row = r#"{"rows":{"rowKeys":["{b}"]}}"#;
    team.expect(
        "POST data:readRows",
        row,
        200,
        &[r#""value":"{new}""#, three],
    );
    team.clock.0.fetch_add(61_000, Ordering::Relaxed);
    let left = team.expect("POST data:readRows", row, 200, &[r#""value":"{new}""#]);
    assert!(!left.contains(&encoded(three)), "{left}");
    team.expect(
        "GET data:sampleRowKeys",
        "",
        200,
        &[r#"[{"offsetBytes":""#, r#""rowKey":""}]"#],
    );

    team.steps(&[
        ("DELETE @", "", 400, "deletionProtection"),
        ("PATCH @/tables/events?updateMask=deletionProtection", "{}", 200, r#""done":true"#),
        ("POST @/tables/events:dropRowRange", r#"{"rowKeyPrefix":"{b}"}"#, 200, "{}"),
        ("POST data:readRows", row, 200, "[]"),
        ("POST data:readRows", "{}", 200, r#""rowKey":"{B}""#),
        ("DELETE @", "", 200, "{}"),
        ("POST data:readRows", "{}", 404, "NOT_FOUND"),
    ]);
    let count = "SELECT count(*) FROM gcp_bigtable_cells";
    assert_eq!(team.db.query_row(count, [], |r| r.get::<_, i64>(0)), Ok(0));
}

/// Both ends of a row key bound the index, so no other row is scanned.
#[test]
fn a_row_is_found_by_its_key() {
    let team = Team::new();
    let span = Span::of(b"b");
    let plan: String = team
        .db
        .query_row(
            &format!("EXPLAIN QUERY PLAN {}", data::span_query(&span)),
            rusqlite::params![1, span.low, span.high],
            |r| r.get(3),
        )
        .unwrap();
    assert!(plan.contains("key>? AND key<?"), "{plan}");
}

/// Instances, clusters, app profiles and tables refuse what Bigtable refuses.
#[test]
#[rustfmt::skip]
fn configuration_is_checked() {
    let mut team = Team::new();
    let east = |rest: &str| {
        format!(r#"{{"location":"projects/tenkacloud-local/locations/us-east1-b",{rest}}}"#)
    };
    let scaling = |high: u8, cpu: u8, storage: u16| {
        format!(
            r#""clusterConfig":{{"clusterAutoscalingConfig":{{"autoscalingLimits":{{"minServeNodes":1,"maxServeNodes":{high}}},"autoscalingTargets":{{"cpuUtilizationPercent":{cpu},"storageUtilizationGibPerNode":{storage}}}}}}}"#
        )
    };
    let named = |rest: &str| CREATE.replace(r#""displayName":"Orders""#, rest);
    team.steps(&[
        ("POST ~/instances", &CREATE.replace("orders-1", "x"), 400, "instanceId must have 6 to 33"),
        ("POST ~/instances", &named(""), 400, "instance.displayName is required."),
        ("POST ~/instances", &named(r#""displayName":"O","state":"READY""#), 400, "output only"),
        ("POST ~/instances", &named(r#""displayName":"O","labels":{"Bad":"x"}"#), 400, "Label"),
        ("POST ~/instances", &named(r#""displayName":"O","type":"HUGE""#), 400, "type must be"),
        ("POST ~/instances", r#"{"instanceId":"orders-1","instance":{"displayName":"O"}}"#, 400, "at least one cluster."),
        ("POST ~/instances", CREATE, 200, r#""done":true"#),
        ("POST ~/instances", CREATE, 409, "ALREADY_EXISTS"),
        ("PATCH @?updateMask=displayName,labels,type,edition", r#"{"displayName":"Shop","labels":{"team":"red"}}"#, 200, "UpdateInstanceMetadata"),
        ("PATCH @?updateMask=state", "{}", 400, "updateMask must name fields"),
        ("GET @", "", 200, r#""displayName":"Shop""#),
        ("GET ~/instances", "", 200, r#""labels":{"team":"red"}"#),
        ("GET ~/instances/other-1", "", 404, "NOT_FOUND"),
        ("GET @?why=1", "", 400, "not supported by this method"),
        ("GET @/nothing", "", 501, "UNIMPLEMENTED"),
    ]);

    let bare = scaling(2, 60, 0).replace(r#","storageUtilizationGibPerNode":0"#, "");
    let create = "POST @/clusters?clusterId=orders-c2";
    team.steps(&[
        ("POST @/clusters?clusterId=c", &east(r#""serveNodes":1"#), 400, "A cluster ID must have 6 to 40"),
        (create, &east(r#""serveNodes":1"#).replace("us-east1-b", "mars"), 400, "cluster.location must be"),
        (create, &east(r#""serveNodes":1"#).replace("us-east1-b", "us-central1-a"), 400, "A zone can hold one cluster"),
        (create, &east(r#""serveNodes":1,"state":"READY""#), 400, "output only"),
        (create, &east(r#""serveNodes":3,"nodeScalingFactor":"NODE_SCALING_FACTOR_2X""#), 400, "must be even"),
        (create, &east(&format!(r#""serveNodes":1,{bare}"#)), 400, "not both"),
        (create, &east(&scaling(11, 60, 0)), 400, "ten times"),
        (create, &east(&scaling(2, 90, 0)), 400, "cpuUtilizationPercent must be from 10 to 80."),
        (create, &east(&scaling(2, 60, 9000)), 400, "from 2560 to 5120"),
        (create, &east(&format!(r#""defaultStorageType":"HDD",{}"#,scaling(2, 60, 9000))), 200, r#""storageUtilizationGibPerNode":9000"#),
        ("PATCH @/clusters/orders-c2?updateMask=clusterConfig.clusterAutoscalingConfig", "{}", 400, "Set serveNodes"),
        ("PATCH @/clusters/orders-c2?updateMask=serveNodes,clusterConfig", r#"{"serveNodes":2}"#, 200, r#""serveNodes":2"#),
        ("GET @/clusters", "", 200, r#"/clusters/orders-c2""#),
    ]);

    let batch = "POST @/appProfiles?appProfileId=batch";
    team.steps(&[
        ("POST @/appProfiles?appProfileId=.", r#"{"singleClusterRouting":{"clusterId":"orders-c2"}}"#, 400, "appProfileId must have"),
        (batch, "{}", 400, "either singleClusterRouting or multiClusterRoutingUseAny"),
        (batch, r#"{"singleClusterRouting":{"clusterId":"none-1"}}"#, 404, "NOT_FOUND"),
        (batch, r#"{"singleClusterRouting":{"clusterId":"orders-c2"},"standardIsolation":{"priority":"PRIORITY_LOW"}}"#, 200, r#""priority":"PRIORITY_LOW""#),
        ("POST @/appProfiles?appProfileId=any", r#"{"multiClusterRoutingUseAny":{}}"#, 200, r#""multiClusterRoutingUseAny":{}"#),
        ("PATCH @/appProfiles/any?updateMask=description,etag", r#"{"description":"x","etag":"old"}"#, 409, "app profile has changed"),
        ("PATCH @/appProfiles/any?updateMask=standardIsolation", r#"{"standardIsolation":{"priority":"PRIORITY_HIGH"}}"#, 200, "PRIORITY_HIGH"),
        ("GET @/appProfiles?pageSize=x", "", 400, "Invalid pageSize."),
        ("GET @/appProfiles?pageToken=x", "", 400, "Invalid page token"),
        ("DELETE @/clusters/orders-c2", "", 400, "routes to the cluster"),
        ("DELETE @/appProfiles/batch?ignoreWarnings=true", "", 200, "{}"),
        ("DELETE @/clusters/orders-c2", "", 200, "{}"),
        ("DELETE @/clusters/orders-c1", "", 400, "The last cluster of an instance"),
        ("DELETE @/appProfiles/default?ignoreWarnings=true", "", 400, "The default app profile"),
    ]);
    let first = team.expect(
        "GET @/appProfiles?pageSize=1",
        "",
        200,
        &["/appProfiles/any"],
    );
    let first: Value = serde_json::from_str(&first).unwrap();
    let next = first["nextPageToken"].as_str().unwrap();
    let last = format!("GET @/appProfiles?pageSize=1&pageToken={next}");
    let last = team.expect(&last, "", 200, &["/appProfiles/default"]);
    assert!(!last.contains("nextPageToken"), "{last}");
}

/// A schema says what is wrong with it, and its changes are all made or none.
#[test]
#[rustfmt::skip]
fn schemas_are_checked() {
    let mut team = Team::new();
    team.expect("POST ~/instances", CREATE, 200, &[]);
    let table = |rule: &str| {
        format!(r#"{{"tableId":"other","table":{{"columnFamilies":{{"f":{{"gcRule":{rule}}}}}}}}}"#)
    };
    // The deepest rule in 4 KiB is read, stored and read again.
    let deep = |levels: usize| {
        let (open, close) = (
            r#"{"union":{"rules":["#.repeat(levels),
            "]}}".repeat(levels),
        );
        format!(r#"{open}{{"maxNumVersions":1}}{close}"#)
    };
    team.steps(&[
        ("POST @/tables", &table("1"), 400, "wrong JSON type"),
        ("POST @/tables", &table(r#"{"color":1}"#), 400, "INVALID_ARGUMENT"),
        ("POST @/tables", &table(r#"{"maxNumVersions":0}"#), 400, "at least 1"),
        ("POST @/tables", &table(r#"{"union":{"rules":[]}}"#), 400, "must have rules"),
        ("POST @/tables", &table(r#"{"maxNumVersions":1,"maxAge":"60s"}"#), 400, "must have one of"),
        ("POST @/tables", &table(r#"{"maxAge":"a day"}"#), 400, "maxAge must be a duration"),
        ("POST @/tables", &table(r#"{"maxAge":"0s"}"#), 400, "from one millisecond"),
        ("POST @/tables", &table(&deep(186)), 400, "at most 4 KiB"),
        ("POST @/tables", &table(&deep(185)), 200, r#""maxNumVersions":1"#),
        ("GET @/tables/other", "", 200, r#""maxNumVersions":1"#),
        ("DELETE @/tables/other", "", 200, "{}"),

        ("POST @/tables", r#"{"tableId":"no table"}"#, 400, "tableId must have"),
        ("POST @/tables", r#"{"tableId":"events","table":{"columnFamilies":{"no family":{}}}}"#, 400, "A column family ID must have"),
        ("POST @/tables", r#"{"tableId":"events","table":{"columnFamilies":{"f":{"gcRule":{"intersection":{"rules":[{"maxNumVersions":1},{"maxAge":"3600s"}]}}}}}}"#, 200, r#""intersection""#),
        ("POST @/tables", r#"{"tableId":"events"}"#, 409, "ALREADY_EXISTS"),
        ("GET @/tables/events?view=SCHEMA_VIEW", "", 200, r#""columnFamilies""#),
        ("GET @/tables/events?view=ALL", "", 400, "view"),
        ("GET @/tables?view=NAME_ONLY", "", 200, r#"/tables/events""#),
    ]);

    let change = "POST @/tables/events:modifyColumnFamilies";
    let modify = |all: &str| format!(r#"{{"modifications":[{all}]}}"#);
    team.steps(&[
        (change, &modify(""), 400, "modifications must hold 1 to"),
        (change, &modify(r#"{"id":"g","drop":false}"#), 400, "drop must be true"),
        (change, &modify(r#"{"id":"g","create":{}},{"id":"f","create":{}}"#), 409, "Column family f already exists."),
        (change, &modify(r#"{"id":"none","update":{}}"#), 404, "NOT_FOUND"),
        (change, &modify(r#"{"id":"f","updateMask":"color","update":{}}"#), 400, "updateMask"),
        (change, &modify(r#"{"id":"g","create":{}},{"id":"g","updateMask":"gcRule","update":{"gcRule":{"maxNumVersions":3}}},{"id":"f","drop":true}"#), 200, r#""columnFamilies":{"g":{"gcRule":{"maxNumVersions":3}}}"#),
        ("POST @/tables/events:dropRowRange", r#"{"rowKeyPrefix":""}"#, 400, "Set either rowKeyPrefix"),
        ("POST @/tables/events:dropRowRange", r#"{"deleteAllDataFromTable":false}"#, 200, "{}"),
        ("POST @/tables/events:dropRowRange", r#"{"deleteAllDataFromTable":true}"#, 200, "{}"),
        ("PATCH @/tables/events?updateMask=deletionProtection", r#"{"deletionProtection":true}"#, 200, "UpdateTableMetadata"),
        (change, &modify(r#"{"id":"g","drop":true}"#), 400, "deletionProtection"),
        ("DELETE @/tables/events", "", 400, "deletionProtection"),
        ("GET operations/~/operations?pageSize=1", "", 200, r#""nextPageToken""#),
    ]);
}

/// Every kind of filter acts on two rows of three columns.
#[test]
#[rustfmt::skip]
fn filters_pass_cells() {
    let mut team = Team::with_tables();
    let row = [
        set("f", "p", "1000", "one"),
        set("f", "p", "2000", "two"),
        set("f", "q", "1000", "red"),
        set("g", "p", "3000", "blue"),
    ];
    let body = format!(
        r#"{{"entries":[{{"rowKey":"{{a}}","mutations":[{}]}},{{"rowKey":"{{b}}","mutations":[{}]}}]}}"#,
        row.join(","),
        set("g", "z", "5000", "last")
    );
    team.expect("POST data:mutateRows", &body, 200, &[]);

    // The values that a filter passes, in their order.
    let mut read = |filter: &str| {
        let body = format!(r#"{{"filter":{filter}}}"#);
        let rows = team.expect("POST data:readRows", &body, 200, &[]);
        let rows: Value = serde_json::from_str(&rows).unwrap();
        let chunks = rows
            .as_array()
            .unwrap()
            .iter()
            .flat_map(|row| row["chunks"].as_array().unwrap());
        let values = chunks.map(|chunk| {
            let value = STANDARD.decode(chunk["value"].as_str().unwrap_or_default());
            String::from_utf8(value.unwrap()).unwrap()
        });
        values.collect::<Vec<_>>().join(" ")
    };
    for (filter, values) in [
        (r#"{"passAllFilter":true}"#, "two one red blue last"),
        (r#"{"blockAllFilter":true}"#, ""),
        (r#"{"stripValueTransformer":true}"#, "    "),
        (r#"{"rowKeyRegexFilter":"{b.*}"}"#, "last"),
        (r#"{"familyNameRegexFilter":"g"}"#, "blue last"),
        (r#"{"columnQualifierRegexFilter":"{[q-z]}"}"#, "red last"),
        (r#"{"valueRegexFilter":"{\C[en]\C|\Qred\E}"}"#, "one red"),
        (r#"{"columnRangeFilter":{"familyName":"f","startQualifierOpen":"{p}"}}"#, "red"),
        (r#"{"columnRangeFilter":{"familyName":"none"}}"#, ""),
        (r#"{"valueRangeFilter":{"startValueClosed":"{red}","endValueOpen":"{tx}"}}"#, "two red"),
        (r#"{"timestampRangeFilter":{"startTimestampMicros":"2000","endTimestampMicros":"5000"}}"#, "two blue"),
        (r#"{"cellsPerRowOffsetFilter":3}"#, "blue"),
        (r#"{"cellsPerRowLimitFilter":1}"#, "two last"),
        (r#"{"cellsPerColumnLimitFilter":1}"#, "two red blue last"),
        (r#"{"chain":{"filters":[{"cellsPerColumnLimitFilter":1},{"cellsPerRowOffsetFilter":1}]}}"#, "red blue"),
        (r#"{"interleave":{"filters":[{"columnQualifierRegexFilter":"{q}"},{"valueRegexFilter":"{red|blue}"}]}}"#, "red red blue"),
        (r#"{"condition":{"predicateFilter":{"valueRegexFilter":"{blue}"},"trueFilter":{"familyNameRegexFilter":"g"},"falseFilter":{"passAllFilter":true}}}"#, "blue last"),
        (r#"{"condition":{"predicateFilter":{"valueRegexFilter":"{blue}"}}}"#, ""),
    ] {
        assert_eq!(read(filter), values, "{filter}");
    }

    let nested = format!(
        r#"{}{{"passAllFilter":true}}{}"#,
        r#"{"chain":{"filters":[{"passAllFilter":true},"#.repeat(30),
        "]}}".repeat(30)
    );
    for (filter, why) in [
        (r#"{"passAllFilter":false}"#, "must be true"),
        (r#"{"passAllFilter":true,"blockAllFilter":true}"#, "A filter must have one kind."),
        (r#"{"rowSampleFilter":0.5}"#, "rowSampleFilter is not supported"),
        (r#"{"chain":{"filters":[{"passAllFilter":true}]}}"#, "at least two filters"),
        (r#"{"chain":{"filters":[null,{"passAllFilter":true}]}}"#, "must not hold null"),
        (r#"{"condition":{"trueFilter":{"passAllFilter":true}}}"#, "condition.predicateFilter is required."),
        (r#"{"cellsPerRowLimitFilter":-1}"#, "must not be negative"),
        (r#"{"timestampRangeFilter":{"startTimestampMicros":"3000","endTimestampMicros":"2000"}}"#, "must not be negative or end before it starts"),
        (r#"{"valueRangeFilter":{"startValueClosed":"{b}","endValueOpen":"{a}"}}"#, "must not end before it starts."),
        (r#"{"valueRangeFilter":{"startValueClosed":"{b}","startValueOpen":"{a}"}}"#, "at most one start and one end"),
        (r#"{"valueRegexFilter":"{(}"}"#, "is not valid or not supported"),
        (r#"{"valueRegexFilter":"KGF7MTAwMH0pezEwMDB9"}"#, "is not valid or not supported"), // (a{1000}){1000}
        (r#"{"valueRegexFilter":"KD86YWJjZCl7NDAwfQ=="}"#, "is too large"), // (?:abcd){400}
        (r#"{"valueRegexFilter":1}"#, "base64"),
        (r#"{"familyNameRegexFilter":"a:b"}"#, "colon"),
        (r#"{"columnRangeFilter":{"color":1}}"#, "INVALID_ARGUMENT"),
        ("1", "INVALID_ARGUMENT"),
        (&nested, "levels"),
    ] {
        let body = format!(r#"{{"filter":{filter}}}"#);
        team.expect("POST data:readRows", &body, 400, &[why]);
    }
}

/// The ends of row ranges, and what a read may not ask for.
#[test]
#[rustfmt::skip]
fn rows_are_read_in_ranges() {
    let mut team = Team::with_tables();
    let entries: Vec<String> = ["a", "b", "c", "d"]
        .map(|key| {
            format!(
                r#"{{"rowKey":"{{{key}}}","mutations":[{}]}}"#,
                set("f", "p", "1000", key)
            )
        })
        .into();
    let body = format!(r#"{{"entries":[{}]}}"#, entries.join(","));
    team.expect("POST data:mutateRows", &body, 200, &[]);
    for (rows, keys) in [
        (r#"{}"#, "abcd"),
        (r#"{"rowKeys":["{c}","{a}","{c}","{x}"]}"#, "ac"),
        (r#"{"rowRanges":[{"startKeyClosed":"{a}","endKeyOpen":"{b}"},{"startKeyOpen":"{b}"}]}"#, "acd"),
        (r#"{"rowRanges":[{"startKeyOpen":"{a}","endKeyClosed":"{c}"}]}"#, "bc"),
        (r#"{"rowKeys":["{b}"],"rowRanges":[{"startKeyClosed":"{a}","endKeyClosed":"{c}"},{"startKeyClosed":"{b}","endKeyOpen":"{c}"}]}"#, "abc"),
        (r#"{"rowRanges":[{"startKeyClosed":"{c}","endKeyOpen":""}]}"#, "cd"),
    ] {
        let parts: Vec<String> = keys
            .chars()
            .map(|key| format!(r#""rowKey":"{{{key}}}""#))
            .collect();
        let parts: Vec<&str> = parts.iter().map(String::as_str).collect();
        let all = team.expect(
            "POST data:readRows",
            &format!(r#"{{"rows":{rows}}}"#),
            200,
            &parts,
        );
        assert_eq!(all.matches("rowKey").count(), keys.len(), "{rows}: {all}");
    }
    let two = team.expect(
        "POST data:readRows",
        r#"{"rowsLimit":"2"}"#,
        200,
        &[r#""{b}""#],
    );
    assert_eq!(two.matches("rowKey").count(), 2, "{two}");
    for (body, why) in [
        (r#"{"rowsLimit":"-1"}"#, "rowsLimit must not be negative."),
        (r#"{"reversed":true}"#, "not supported"),
        (r#"{"rows":{"rowRanges":[null]}}"#, "rowRanges must not hold null."),
        (r#"{"rows":{"rowKeys":[""]}}"#, "A row key must have 1 to 4096 bytes."),
        (r#"{"rows":{"rowRanges":[{"startKeyClosed":"{a}","startKeyOpen":"{b}"}]}}"#, "at most one start"),
    ] {
        team.expect("POST data:readRows", body, 400, &[why]);
    }
    team.steps(&[
        ("GET data:sampleRowKeys?appProfileId=none", "", 404, "appProfiles/none"),
        ("POST data:nothing", "{}", 501, "UNIMPLEMENTED"),
    ]);
}

/// A row changes as a whole or not at all.
#[test]
#[rustfmt::skip]
fn mutations_are_checked() {
    let mut team = Team::with_tables();
    let mutate = |all: &str| format!(r#"{{"rowKey":"{{a}}","mutations":[{all}]}}"#);
    let long = "QUFB".repeat(6000);
    let long = format!(r#"{{"setCell":{{"familyName":"f","columnQualifier":"{long}","timestampMicros":"1000"}}}}"#);
    let row = [
        set("f", "p", "1000", "one"),
        set("f", "p", "2000", "two"),
        set("f", "q", "1000", "red"),
        set("g", "p", "3000", "blue"),
    ];
    let request = "POST data:mutateRow";
    let all = r#"{"rowsLimit":"1"}"#;
    team.steps(&[
        (request, &mutate(&row.join(",")), 200, "{}"),
        (request, &mutate(""), 400, "A request must have 1 to"),
        (request, &mutate("{}"), 400, "Each mutation must have one of"),
        (request, &mutate(&set("f", "p", "1", "x")), 400, "a multiple of 1000"),
        (request, &mutate(&format!("{},{}", set("f", "p", "9000", "no"), set("none", "p", "1000", "x"))), 404, "NOT_FOUND"),
        (request, &mutate(r#"{"deleteFromFamily":{"familyName":"none"}}"#), 404, "NOT_FOUND"),
        (request, &mutate(r#"{"deleteFromColumn":{"familyName":"none","columnQualifier":"{p}"}}"#), 404, "NOT_FOUND"),
        (request, &mutate(&long), 400, "at most 16384 bytes"),
        (request, r#"{"rowKey":1,"mutations":[]}"#, 400, "must be base64 strings"),
        (request, r#"{"rowKey":"*","mutations":[]}"#, 400, "is not base64"),
        ("POST data:mutateRows", r#"{"entries":[]}"#, 400, "entries must hold 1 to"),
        ("POST data:mutateRows", r#"{"entries":[{"rowKey":"{a}"}]}"#, 400, "Every entry must have a mutation."),
        ("POST data:checkAndMutateRow", r#"{"rowKey":"{a}"}"#, 400, "A request must have 1 to"),
        // The list that does not apply is checked too.
        ("POST data:checkAndMutateRow", &format!(r#"{{"rowKey":"{{z}}","trueMutations":[{}]}}"#, set("none", "p", "1000", "x")), 404, "NOT_FOUND"),
        ("POST data:readRows", all, 200, r#""qualifier":"{p}","rowKey":"{a}","timestampMicros":"2000","value":"{two}""#),
        (request, &mutate(r#"{"deleteFromColumn":{"familyName":"f","columnQualifier":"{p}","timeRange":{"startTimestampMicros":"1000"}}},{"deleteFromFamily":{"familyName":"g"}}"#), 200, "{}"),
        ("POST data:readRows", all, 200, r#"[{"chunks":[{"commitRow":true,"familyName":"f","qualifier":"{q}""#),
        (request, &mutate(r#"{"deleteFromRow":{}}"#), 200, "{}"),
        ("POST data:readRows", all, 200, "[]"),
    ]);

    let rules = |all: &str| format!(r#"{{"rowKey":"{{a}}","rules":[{all}]}}"#);
    let append = r#"{"familyName":"f","columnQualifier":"{p}","appendValue":"{!}"}"#;
    let modify = "POST data:readModifyWriteRow";
    team.steps(&[
        (modify, &rules(""), 400, "rules must hold 1 to"),
        (modify, &rules(r#"{"familyName":"f","columnQualifier":"{p}"}"#), 400, "either appendValue or incrementAmount"),
        (modify, &rules(&append.replace(r#""f""#, r#""none""#)), 404, "NOT_FOUND"),
        (modify, &rules(append), 200, r#""value":"{!}""#),
        (modify, &rules(&format!("{append},{append}")), 200, r#""value":"{!!!}""#),
        (modify, &rules(r#"{"familyName":"f","columnQualifier":"{p}","incrementAmount":"1"}"#), 400, "needs a value of 8 bytes"),
    ]);

    // Another profile than one with a single cluster has no transactions.
    team.steps(&[
        ("POST @/appProfiles?appProfileId=any", r#"{"multiClusterRoutingUseAny":{}}"#, 200, ""),
        (modify, &rules(append).replace(r#""rules""#, r#""appProfileId":"any","rules""#), 400, "does not allow single-row transactions"),
        (request, &mutate(&set("f", "p", "1000", "x")).replace(r#""mutations""#, r#""appProfileId":"any","mutations""#), 200, "{}"),
    ]);
}
