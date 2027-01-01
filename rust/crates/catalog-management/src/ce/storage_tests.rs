use super::{DAY, Fault, ReportError, Reports, Session, record};
use rusqlite::Connection;
use serde_json::{Value, json};

const FIRST: i64 = 1767225600;
fn grant(_: &str, _: &str) -> bool {
    true
}
fn reports<'a>(principal: &'a str, key: &'a [u8; 32]) -> Reports<'a> {
    Reports {
        account: "000000000000",
        now: FIRST + 4 * DAY + 60,
        enabled: true,
        session: Some(Session {
            principal,
            page_key: key,
        }),
        allow: &grant,
    }
}
fn history() -> Value {
    json!({"TimePeriod":{"Start":"2026-01-01","End":"2026-01-06"},"Granularity":"DAILY","Metrics":["UsageQuantity","UnblendedCost"]})
}
#[test]
fn daily_pages_bind_every_selected_observation_and_recheck_permissions() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch(include_str!(
        "../../../../generated/schema/cost-explorer.sql"
    ))
    .unwrap();
    let tx = db.transaction().unwrap();
    tx.execute_batch(
        "INSERT INTO buckets VALUES('alpha','us-east-1','today');
 INSERT INTO objects VALUES('alpha','a','','','',X'010203');",
    )
    .unwrap();
    for day in 0..5 {
        if day == 4 {
            tx.execute_batch(
                "INSERT INTO buckets VALUES('beta','us-west-2','today');
 INSERT INTO objects VALUES('beta','a','','','',X'0102');",
            )
            .unwrap();
        }
        record(&tx, FIRST + DAY * day, 3, &grant).unwrap();
        record(&tx, FIRST + DAY * day + 1, 7, &grant).unwrap();
    }
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let op = "GetCostAndUsage";
    let host = reports("local", &[1; 32]);
    let mut input = history();
    let first = host.query(&tx, op, &input).unwrap();
    let days = first["ResultsByTime"].as_array().unwrap();
    assert_eq!(days.len(), 4);
    assert_eq!(days[0]["Total"]["UnblendedCost"]["Amount"], "0.000021");
    assert_eq!(days[3]["Estimated"], false);
    let restricted = Reports {
        allow: &|_, arn| arn != "arn:aws:s3:::beta",
        ..reports("local", &[1; 32])
    };
    assert_eq!(
        restricted.query(&tx, op, &input),
        Err(ReportError::Service(Fault::Denied))
    );
    input["NextPageToken"] = first["NextPageToken"].clone();
    let last = host.query(&tx, op, &input).unwrap();
    assert!(last.get("NextPageToken").is_none());
    let day = &last["ResultsByTime"][0];
    assert_eq!(day["TimePeriod"]["Start"], "2026-01-05");
    assert_eq!(day["Estimated"], true);
    assert_eq!(day["Total"]["UsageQuantity"]["Amount"], "5");
    assert_eq!(day["Total"]["UnblendedCost"]["Amount"], "0.000035");
    for other in [reports("local", &[2; 32]), reports("other", &[1; 32])] {
        assert_eq!(
            other.query(&tx, op, &input),
            Err(ReportError::Service(Fault::InvalidToken))
        );
    }
    let restricted = Reports {
        allow: &|_, arn| arn != "arn:aws:s3:::alpha",
        ..reports("local", &[1; 32])
    };
    assert_eq!(
        restricted.query(&tx, op, &input),
        Err(ReportError::Service(Fault::Denied))
    );
    record(&tx, FIRST + 4 * DAY + 2, 7, &grant).unwrap();
    assert_eq!(
        host.query(&tx, op, &input),
        Err(ReportError::RequestChanged)
    );
}
#[test]
fn metadata_pages_are_sorted_filtered_and_scoped() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!(
        "../../../../generated/schema/cost-explorer.sql"
    ))
    .unwrap();
    let tx = db.transaction().unwrap();
    let buckets:Vec<_>=(0..19).rev().map(|i|json!({"Bucket":format!("local-{i}"),"Region":format!("region-{i:02}"),"Bytes":1,"Tags":{"team":format!("Blue-{i:02}")}})).collect();
    tx.execute(
        "INSERT INTO aws_ce_observations VALUES(?,1,?)",
        rusqlite::params![FIRST + 4 * DAY, json!(buckets).to_string()],
    )
    .unwrap();
    let host = reports("local", &[1; 32]);
    for (op, field, key) in [
        ("GetTags", "Tags", "TagKey"),
        ("GetDimensionValues", "DimensionValues", "Dimension"),
    ] {
        let mut input = json!({"TimePeriod":{"Start":"2026-01-05","End":"2026-01-06"}});
        input[key] = json!(if op == "GetTags" { "team" } else { "REGION" });
        let first = host.query(&tx, op, &input).unwrap();
        assert_eq!(first["TotalSize"], 19);
        assert_eq!(first["ReturnSize"], 16);
        input["NextPageToken"] = first["NextPageToken"].clone();
        let next = host.query(&tx, op, &input).unwrap();
        assert_eq!(next["ReturnSize"], 3);
        assert_eq!(next["TotalSize"], 19);
        assert_eq!(
            next[field][0],
            if op == "GetTags" {
                json!("Blue-16")
            } else {
                json!({"Value":"region-16"})
            }
        );
        input["SearchString"] = json!("-18");
        assert_eq!(
            host.query(&tx, op, &input),
            Err(ReportError::RequestChanged)
        );
        input.as_object_mut().unwrap().remove("NextPageToken");
        assert_eq!(host.query(&tx, op, &input).unwrap()["TotalSize"], 1);
    }
}
