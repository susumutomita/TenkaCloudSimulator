use super::*;
const REGION: &str = "us-east-1";
const GROUPS: &str = "DescribeLogGroups";
const STREAMS: &str = "DescribeLogStreams";
const EVENTS: &str = "GetLogEvents";

fn fixture() -> rusqlite::Connection {
    let db = crate::schema::test_db().unwrap();
    db.execute_batch("INSERT INTO aws_logs_settings VALUES(1,zeroblob(32));
 INSERT INTO aws_logs_groups VALUES('us-east-1','a','original',1),('us-east-1','b','other',2);
 INSERT INTO aws_logs_retention VALUES('us-east-1','a',14);
 INSERT INTO aws_logs_streams VALUES('us-east-1','a','s','stream1',2),('us-east-1','a','t','stream2',3),('us-east-1','a','z','stream3',4);
 INSERT INTO aws_logs_events(region,group_name,stream_name,timestamp,ingested,message) VALUES
 ('us-east-1','a','s',0,10,'雪'),('us-east-1','a','s',1,11,'two'),('us-east-1','a','s',1,12,'end'),('us-east-1','a','t',1,9,'a');").unwrap();
    db
}
#[test]
fn signed_groups_count_utf8_bytes_and_reject_scope_and_expiry() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let mut i = Input {
        limit: Some(1),
        ..Default::default()
    };
    let first = query(&tx, 100, REGION, GROUPS, &i).unwrap();
    let group = &first["logGroups"][0];
    assert_eq!(group["storedBytes"], 10);
    assert_eq!(group["retentionInDays"], 14);
    assert_eq!(
        group["arn"],
        "arn:aws:logs:us-east-1:000000000000:log-group:a:*"
    );
    i.next_token = first["nextToken"].as_str().unwrap().into();
    // Independent HMAC-SHA256 test vector with a synthetic all-zero key.
    assert_eq!(
        i.next_token,
        "eyJzIjoiW1wiZ3JvdXBzXCIsXCJ1cy1lYXN0LTFcIixcIlwiXSIsIm4iOiJhIiwiZSI6ODY0MDAxMDB9.pl8AqaRumX8GhtLPJ1kVEISfEto19Yt3RQ4MdfD8Yf8"
    );
    let last = query(&tx, 86400099, REGION, GROUPS, &i).unwrap();
    assert_eq!(last["logGroups"][0]["logGroupName"], "b");
    assert!(last.get("nextToken").is_none());
    assert!(query(&tx, 86400100, REGION, GROUPS, &i).is_err());
    i.log_group_name_prefix = "b".into();
    assert!(query(&tx, 100, REGION, GROUPS, &i).is_err());
    i.log_group_name_prefix.clear();
    i.next_token.push('=');
    assert_eq!(
        query(&tx, 100, REGION, GROUPS, &i).unwrap_err().1,
        "Invalid pagination token."
    );
}
#[test]
fn descending_streams_break_ties_by_name_and_fence_recreated_groups() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let mut i = Input {
        log_group_name: "a".into(),
        limit: Some(1),
        descending: true,
        order_by: "LastEventTime".into(),
        ..Default::default()
    };
    for name in ["t", "s", "z"] {
        let page = query(&tx, 500, REGION, STREAMS, &i).unwrap();
        let stream = &page["logStreams"][0];
        assert_eq!(stream["logStreamName"], name);
        if name == "z" {
            assert!(stream.get("firstEventTimestamp").is_none());
            break;
        }
        if name == "s" {
            assert_eq!(stream["firstEventTimestamp"], 0);
            assert_eq!(stream["lastIngestionTime"], 12)
        }
        i.next_token = page["nextToken"].as_str().unwrap().into();
    }
    tx.execute("UPDATE aws_logs_groups SET generation='new'", [])
        .unwrap();
    assert_eq!(
        query(&tx, 501, REGION, STREAMS, &i).unwrap_err().1,
        "Pagination token belongs to a deleted log group."
    );
}

#[test]
fn reverse_after_exhaustion_keeps_boundary_and_ties() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let mut i = Input {
        log_group_name: "a".into(),
        log_stream_name: "s".into(),
        limit: Some(1),
        start_from_head: true,
        ..Default::default()
    };
    for msg in ["雪", "two", "end"] {
        let page = query(&tx, 100, REGION, EVENTS, &i).unwrap();
        assert_eq!(page["events"][0]["message"], msg);
        i.next_token = page["nextForwardToken"].as_str().unwrap().into();
    }
    let end = query(&tx, 101, REGION, EVENTS, &i).unwrap();
    assert_eq!(end["events"], json!([]));
    assert_eq!(end["nextForwardToken"], i.next_token);
    i.start_from_head = false;
    assert_eq!(
        query(&tx, 102, REGION, EVENTS, &i).unwrap_err().1,
        "A nextForwardToken requires startFromHead=true."
    );
    i.next_token = end["nextBackwardToken"].as_str().unwrap().into();
    for msg in ["end", "two", "雪"] {
        let page = query(&tx, 102, REGION, EVENTS, &i).unwrap();
        assert_eq!(page["events"][0]["message"], msg);
        i.next_token = page["nextBackwardToken"].as_str().unwrap().into();
    }
    let start = query(&tx, 103, REGION, EVENTS, &i).unwrap();
    assert_eq!(start["nextBackwardToken"], i.next_token);
    i.next_token = start["nextForwardToken"].as_str().unwrap().into();
    i.start_from_head = true;
    assert_eq!(
        query(&tx, 104, REGION, EVENTS, &i).unwrap()["events"][0]["message"],
        "雪"
    );
    tx.execute("UPDATE aws_logs_streams SET generation='new'", [])
        .unwrap();
    assert_eq!(
        query(&tx, 104, REGION, EVENTS, &i).unwrap_err().1,
        "Pagination token belongs to another stream generation."
    );
}

#[test]
fn exclusive_end_and_byte_budget() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let mut i = Input {
        log_group_name: "a".into(),
        log_stream_name: "s".into(),
        end_time: Some(1),
        ..Default::default()
    };
    let page = query(&tx, 10, REGION, EVENTS, &i).unwrap();
    assert_eq!(
        page["events"],
        json!([{"message":"雪","timestamp":0,"ingestionTime":10}])
    );
    i.end_time = None;
    i.start_from_head = true;
    tx.execute(
        "UPDATE aws_logs_events SET message=? WHERE timestamp=0",
        ["a".repeat((1 << 20) - 26)],
    )
    .unwrap();
    let page = query(&tx, 10, REGION, EVENTS, &i).unwrap();
    assert_eq!(page["events"].as_array().unwrap().len(), 1);
}

#[test]
fn nested_scope_round_trips_long_escaped_stream_names() {
    let mut db = fixture();
    let tx = db.transaction().unwrap();
    let name = "\u{1}".repeat(512);
    tx.execute(
        "INSERT INTO aws_logs_streams VALUES(?,'a',?,'long',10)",
        (REGION, &name),
    )
    .unwrap();
    let mut i = Input {
        log_group_name: "a".into(),
        log_stream_name: name,
        start_from_head: true,
        ..Default::default()
    };
    let first = query(&tx, 10, REGION, EVENTS, &i).unwrap();
    i.next_token = first["nextForwardToken"].as_str().unwrap().into();
    assert!(i.next_token.len() > 4096);
    let second = query(&tx, 12, REGION, EVENTS, &i).unwrap();
    assert_eq!(first["nextForwardToken"], second["nextForwardToken"]);
    i.start_time = Some(0);
    assert_eq!(
        query(&tx, 13, REGION, EVENTS, &i).unwrap_err().1,
        "Invalid, expired, or differently scoped pagination token."
    );
}
