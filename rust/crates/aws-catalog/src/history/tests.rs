use super::*;
use crate::store::testing::db;

#[cfg(any(feature = "all-services", feature = "service-textract"))]
fn event(id: &str) -> Event<'_> {
    Event {
        account: "000000000000",
        event_id: id,
        request_id: "fallback",
        address: "[::1]:5000",
        now: OffsetDateTime::UNIX_EPOCH + time::Duration::milliseconds(10_000_000_123),
    }
}

#[test]
fn read_classification_host_and_clipping() {
    for kind in ["read", "list", "list-tags"] {
        assert!(read_only(kind, "Delete"));
    }
    for kind in ["create", "update", "put", "delete", "tag", "untag"] {
        assert!(!read_only(kind, "Get"));
    }
    assert!(read_only("native", "BatchGetThing"));
    assert!(!read_only("native", "Execute"));
    assert_eq!(host("127.0.0.1:42"), "127.0.0.1");
    assert_eq!(host("[::1]:5000"), "::1");
    assert_eq!(host("2001:db8::1"), "2001:db8::1");
    assert_eq!(clip(&format!("{}字", "a".repeat(1023))).len(), 1023);
}

#[cfg(any(feature = "all-services", feature = "service-textract"))]
#[test]
fn recorded_identity_and_error_are_bounded_without_request_or_response_data() {
    let db = db();
    let service = crate::load("textract").unwrap();
    let name = "GetAdapter";
    let crate::Route::Declared { spec, .. } = service.route(name) else {
        panic!()
    };
    let request = http::Request::builder()
        .header(
            "authorization",
            "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/region",
        )
        .header("user-agent", "example <client>")
        .body(b"ignored".to_vec())
        .unwrap();
    let call = Context {
        service: &service,
        name,
        spec,
        request: &request,
        principal: "simulator-admin",
        endpoint: "east",
        region: "other".into(),
        caller_region: "other".into(),
        request_id: "unused",
    };
    let reply = http::Response::builder()
        .status(403)
        .header("X-Amzn-ErrorType", "AccessDeniedException")
        .header("X-Amzn-RequestId", "returned")
        .body(br#"{"Message":"Rejected","details":"ignored"}"#.to_vec())
        .unwrap();
    record(&db, &call, &reply, &event("first")).unwrap();
    let saved:String=db.query_row("SELECT record FROM aws_cloudtrail_events WHERE event_id='first' AND event_s=10000000 AND region='east' AND source='textract.amazonaws.com' AND name='GetAdapter' AND read_only='true' AND username='simulator-admin' AND access_key='TCSIMEXAMPLE' AND resources='[]' AND synthetic=0",[],|r|r.get(0)).unwrap();
    assert!(saved.contains(r#"example \u003cclient\u003e"#));
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&saved).unwrap(),
        serde_json::json!({
        "awsRegion":"east","eventName":"GetAdapter","eventTime":"1970-04-26T17:46:40Z","eventVersion":"1.11",
        "eventSource":"textract.amazonaws.com","userIdentity":{"type":"Unknown","principalId":"simulator-admin","userName":"simulator-admin","accountId":"000000000000","accessKeyId":"TCSIMEXAMPLE"},
        "sourceIPAddress":"::1","requestParameters":null,"responseElements":null,"requestID":"returned","eventID":"first","readOnly":true,"eventType":"AwsApiCall","managementEvent":true,"recipientAccountId":"000000000000","eventCategory":"Management","userAgent":"example <client>","errorCode":"AccessDeniedException","errorMessage":"Rejected"
        })
    );
    let failed = http::Response::builder().status(500).body(vec![]).unwrap();
    record(&db, &call, &failed, &event("second")).unwrap();
    record(&db, &call, &Response::new(vec![]), &event("second")).unwrap();
    let second: String = db
        .query_row(
            "SELECT record FROM aws_cloudtrail_events WHERE event_id='second'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert!(second.contains(r#""requestID":"fallback""#));
    assert!(!second.contains("errorCode"));
}

#[test]
fn pruning_counts_committed_events_per_region_and_preserves_supplied_rows_within_window() {
    let db = db();
    db.execute_batch("INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record,synthetic) VALUES
 ('east','expired',0,'','','','','','',1),
 ('east','edge',2224000,'','','','','','',1),
 ('west','untouched',0,'','','','','','',0);
 WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<10000)
 INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
 SELECT 'east',n,10000000,'','','','','','' FROM numbers;").unwrap();
    let add = |id: &str| {
        insert(
            &db,
            "east",
            10000000,
            rusqlite::params!["east", id, 10000000, "", "", "", "", "", "{}", "[]"],
        )
    };
    add("first").unwrap();
    let present = |id: &str| {
        db.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_cloudtrail_events WHERE event_id=?)",
            [id],
            |r| r.get::<_, bool>(0),
        )
        .unwrap()
    };
    assert!(!present("expired"));
    assert!(present("edge") && present("untouched") && !present("1") && present("2"));
    assert!(add("first").is_err());
    for i in 1..256 {
        add(&format!("more{i}")).unwrap();
    }
    assert!(present("2"));
    add("next").unwrap();
    assert!(!present("257") && present("258") && present("edge"));
}
