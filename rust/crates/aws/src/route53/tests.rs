use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::Relaxed},
    time::Duration,
};
#[derive(Default)]
struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
}
use tenka_sim_core::{Task, policy::Policy};

const CREATE: &str = r#"<?xml version="1.0" encoding="UTF-8"?>
<CreateHostedZoneRequest xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Name>Example.TEST</Name><CallerReference>request1</CallerReference><HostedZoneConfig><Comment>Web &amp; Mail</Comment><PrivateZone>false</PrivateZone></HostedZoneConfig></CreateHostedZoneRequest>"#;
fn request(method: &str, path: &str, body: &str) -> Input {
    Request::builder()
        .method(method)
        .uri(format!("{PREFIX}{path}"))
        .header("content-type", "text/xml; charset=UTF-8")
        .body(body.as_bytes().to_vec())
        .unwrap()
}
fn value(response: &Reply, tag: &str) -> String {
    let s = std::str::from_utf8(response.body()).unwrap();
    let doc = roxmltree::Document::parse(s).unwrap();
    doc.descendants()
        .find(|n| n.tag_name().name() == tag)
        .unwrap()
        .text()
        .unwrap_or_default()
        .to_string()
}
fn batch(action: &str) -> String {
    format!(
        "<ChangeResourceRecordSetsRequest><ChangeBatch><Changes><Change><Action>{action}</Action><ResourceRecordSet><Name>1.example.test.</Name><Type>PTR</Type><TTL>60</TTL><ResourceRecords><ResourceRecord><Value>WwW.Test</Value></ResourceRecord><ResourceRecord><Value>app.test.</Value></ResourceRecord></ResourceRecords></ResourceRecordSet></Change></Changes></ChangeBatch></ChangeResourceRecordSetsRequest>"
    )
}
#[test]
fn lifecycle_and_numeric_type_order() {
    let mut db = crate::schema::test_db().unwrap();
    let clock = Clock::default();
    let mut call =
        |m: &str, p: &str, b: &str| handle(&mut db, &clock, ADMINISTRATOR, &request(m, p, b));
    let created = call("POST", "hostedzone", CREATE);
    assert_eq!(created.status(), 201);
    assert_eq!(value(&created, "Name"), "example.test.");
    assert_eq!(value(&created, "ResourceRecordSetCount"), "2");
    assert_eq!(value(&created, "SubmittedAt"), "1970-01-01T00:00:00Z");
    let zone = value(&created, "Id");
    let path = zone.trim_start_matches('/');
    assert_eq!(created.headers()["location"], format!("{PREFIX}{path}"));
    assert_eq!(call("POST", "hostedzone", CREATE).status(), 409);
    assert_eq!(value(&call("GET", "hostedzone", ""), "Id"), zone);
    assert_eq!(value(&call("GET", path, ""), "Comment"), "Web & Mail");
    let sets = format!("{path}/rrset");
    let change = call("POST", &sets, &batch("CREATE"));
    assert_eq!(change.status(), 200);
    let change = value(&change, "Id");
    assert_eq!(
        value(&call("DELETE", path, ""), "Code"),
        "HostedZoneNotEmpty"
    );
    let first = call("GET", &format!("{sets}?maxitems=1"), "");
    assert_eq!(value(&first, "Type"), "NS");
    assert_eq!(value(&first, "NextRecordType"), "SOA");
    let second = call("GET", &format!("{sets}?name=example.test&type=SOA"), "");
    assert!(std::str::from_utf8(second.body()).unwrap().contains(
        "<ResourceRecord><Value>app.test.</Value></ResourceRecord><ResourceRecord><Value>www.test.</Value></ResourceRecord>"
    ));
    let answer = call(
        "GET",
        &format!("testdnsanswer?hostedzoneid={zone}&recordname=1.EXAMPLE.test&recordtype=PTR"),
        "",
    );
    assert_eq!(value(&answer, "RecordName"), "1.EXAMPLE.test");
    assert_eq!(value(&answer, "RecordDataEntry"), "app.test.");
    assert_eq!(call("POST", &sets, &batch("DELETE")).status(), 200);
    assert_eq!(call("DELETE", path, "").status(), 200);
    assert_eq!(call("GET", path, "").status(), 404);
    assert_eq!(
        call("GET", change.trim_start_matches('/'), "").status(),
        200
    );
}
#[test]
fn policy_and_route_selection() {
    let mut db = crate::schema::test_db().unwrap();
    let p=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"route53:*","Resource":"*"},{"Effect":"Deny","Action":"ec2:DescribeVpcs","Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db).create("dns", &p).unwrap();
    let mut r = request("POST", "hostedzone", CREATE);
    assert!(matches(&r));
    let denied = handle(&mut db, &Clock::default(), "dns", &r);
    assert_eq!(denied.status(), 403);
    assert_eq!(denied.headers()["x-simulator-iam-decision"], "explicitDeny");
    assert_eq!(
        value(&denied, "Message"),
        "CreateHostedZone requires ec2:DescribeVpcs."
    );
    r.headers_mut()
        .insert("x-simulator-service", "s3".parse().unwrap());
    assert!(!matches(&r));
    r.headers_mut()
        .append("x-simulator-service", "route53".parse().unwrap());
    assert!(matches(&r));
    let refused = handle(&mut db, &Clock::default(), ADMINISTRATOR, &r);
    assert_eq!(refused.status(), 400);
    assert!(!refused.headers().contains_key("x-simulator-iam-decision"));
}
#[test]
fn exact_shape_and_canonical_values() {
    for body in [
        format!("{CREATE}<extra/>"),
        CREATE.replace("PrivateZone>false", "PrivateZone> "),
        CREATE.replace("<Name>", "<Name>bad</Name><Name>"),
        CREATE.replace("<Name>", "<Name a='b'>"),
        CREATE.replace(NAMESPACE, "urn:other"),
        CREATE.replace("<Name>", "<Name><nested/>"),
        format!("<!DOCTYPE test>{CREATE}"),
    ] {
        assert!(xml::zone(body.as_bytes()).is_err());
    }
    assert!(dns::name("K.example.test").is_err());
    let token = format!("_{}.example.test", "AB".repeat(16));
    assert!(dns::owner(&token, "CNAME").is_ok());
    assert!(dns::owner(&token, "PTR").is_err());
    let selector = format!("{}._domainkey.example.test", "a".repeat(32));
    assert!(dns::owner(&selector, "CNAME").is_ok());
    assert!(dns::owner(&selector, "TXT").is_err());
    let mut alias = Record {
        name: "a.example.test.".into(),
        kind: "CNAME".into(),
        ttl: Some(60),
        values: vec!["a.example.test.".into()],
    };
    assert_eq!(
        dns::resolve(
            "example.test.",
            std::slice::from_ref(&alias),
            &alias.name,
            "A"
        )
        .unwrap()
        .0,
        "SERVFAIL"
    );
    alias.values[0] = "elsewhere.test.".into();
    assert_eq!(
        dns::resolve(
            "example.test.",
            std::slice::from_ref(&alias),
            &alias.name,
            "A"
        )
        .unwrap_err()
        .0,
        "NotImplemented"
    );
}
#[test]
fn receipt_fault_rolls_back_records_and_oldest_eviction() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction()?;
    let (z, c) = store::create(
        &tx,
        &host,
        "example.test".into(),
        "one".into(),
        String::new(),
    )?;
    tx.execute_batch(
        "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<9999)
        INSERT INTO aws_route53_changes SELECT 'quota'||x,'{}' FROM n;
        CREATE TRIGGER corrupt AFTER INSERT ON aws_route53_changes BEGIN
            UPDATE aws_route53_changes SET document='{}' WHERE id=NEW.id; END;",
    )?;
    tx.commit()?;
    let reply = handle(
        &mut db,
        &host,
        ADMINISTRATOR,
        &request(
            "POST",
            &format!("hostedzone/{}/rrset", z.id),
            &batch("UPSERT"),
        ),
    );
    assert_eq!(reply.status(), 500);
    let tx = db.transaction()?;
    assert_eq!(store::snapshot(&tx, &z.id)?.1.len(), 2);
    assert_eq!(
        store::get_change(&tx, c.id.trim_start_matches("/change/"))?.id,
        c.id
    );
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_route53_changes", [], |r| r
            .get::<_, i64>(0))?,
        10000
    );
    Ok(())
}

#[test]
fn xml_failure_order_never_creates_a_zone() {
    let mut db = crate::schema::test_db().unwrap();
    for (body, message) in [
        (
            CREATE.replace("version=\"1.0\"", "version='1.1'"),
            "Malformed XML.",
        ),
        ("<!".into(), "Malformed XML."),
        (format!("text{CREATE}"), "Unexpected XML text."),
    ] {
        let reply = handle(
            &mut db,
            &Clock::default(),
            ADMINISTRATOR,
            &request("POST", "hostedzone", &body),
        );
        assert_eq!(reply.status(), 400);
        assert_eq!(value(&reply, "Message"), message);
        let count:i64=db.query_row("SELECT (SELECT count(*) FROM aws_route53_zones)+(SELECT count(*) FROM aws_route53_records)+(SELECT count(*) FROM aws_route53_changes)",[],|row|row.get(0)).unwrap();
        assert_eq!(count, 0);
    }
}

#[test]
fn comments_before_xml_declarations_preserve_version_checks() {
    let mut db = crate::schema::test_db().unwrap();
    let body = format!("<!--note-->{CREATE}");
    let call = |db: &mut Connection, s: &str| {
        handle(
            db,
            &Clock::default(),
            ADMINISTRATOR,
            &request("POST", "hostedzone", s),
        )
    };
    let bad = call(&mut db, &body.replace("version=\"1.0\"", "version=\"1.1\""));
    assert_eq!(bad.status(), 400);
    assert_eq!(value(&bad, "Message"), "Malformed XML.");
    assert_eq!(call(&mut db, &body).status(), 201);
}
