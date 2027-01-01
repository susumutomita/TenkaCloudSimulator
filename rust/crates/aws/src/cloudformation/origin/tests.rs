use super::*;
use crate::cfn::store;
use serde_json::json;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{Identities, Policy},
};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(self.0.fetch_add(1, Ordering::Relaxed));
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

const ALB: &str =
    "arn:aws:elasticloadbalancing:us-west-2:000000000000:loadbalancer/app/test/0123456789abcdef";

fn stack() -> Record {
    let mut stack = Record {
        id: "abc".into(),
        region: "us-east-1".into(),
        name: "demo".into(),
        status: "CREATE_COMPLETE".into(),
        ..Default::default()
    };
    let properties = json!({"VpcOriginEndpointConfig":{"Name":"demo","Arn":ALB,"OriginProtocolPolicy":"http-only"},"Tags":[{"Key":"owner","Value":"local"}]});
    let mut attrs = BTreeMap::new();
    let physical_id = compile(
        &stack,
        "Origin",
        from_json(&properties).object().unwrap(),
        &mut attrs,
    )
    .unwrap();
    assert_eq!(physical_id, "vo_4bdd0155d1d889ce");
    assert_eq!(attrs["Origin.Id"], physical_id);
    assert_eq!(
        attrs["Origin.Arn"],
        format!("arn:aws:cloudfront::000000000000:vpcorigin/{physical_id}")
    );
    stack.resources.push(Resource {
        kind: KIND.into(),
        logical_id: "Origin".into(),
        physical_id,
        properties,
        ..Default::default()
    });
    stack
}

#[test]
fn native_lifecycle_rejects_drift_and_rolls_back_unavailable_endpoints() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let mut s = stack();
    {
        let tx = db.transaction().unwrap();
        assert_eq!(
            store::insert(&tx, &host, &mut s).unwrap_err().1,
            "The endpoint Application Load Balancer does not exist."
        );
    }
    db.execute("INSERT INTO aws_elb_load_balancers(arn,region,name,document) VALUES(?,'us-west-2','test',?)",[ALB,r#"{"Scheme":"internet-facing"}"#]).unwrap();
    {
        let tx = db.transaction().unwrap();
        assert_eq!(
            store::insert(&tx, &host, &mut s).unwrap_err().1,
            "Use an internal Application Load Balancer."
        );
    }
    db.execute(
        "UPDATE aws_elb_load_balancers SET document=?",
        [r#"{"Scheme":"internal"}"#],
    )
    .unwrap();
    let tx = db.transaction().unwrap();
    store::insert(&tx, &host, &mut s).unwrap();
    let document: String = tx
        .query_row(
            "SELECT document FROM aws_cloudfront_vpc_origins WHERE alb=? AND name='demo'",
            [ALB],
            |r| r.get(0),
        )
        .unwrap();
    let saved: String = tx
        .query_row(
            "SELECT document FROM aws_cfn_stacks WHERE id='abc'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    let saved: Record = serde_json::from_str(&saved).unwrap();
    let r = &saved.resources[0];
    assert_eq!(r.state_parts["ETag"].len(), 16);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&document).unwrap(),
        json!({
            "ID":r.physical_id,"ARN":arn(&r.physical_id),"Status":"Deployed",
            "CreatedTime":"1970-01-01T00:00:00.123Z","LastModifiedTime":"1970-01-01T00:00:00.123Z",
            "Config":{"Name":"demo","ARN":ALB,"HTTPPort":80,"HTTPSPort":443,"OriginProtocolPolicy":"http-only","OriginSslProtocols":null},
            "ETag":r.state_parts["ETag"],"Tags":[{"Key":"owner","Value":"local"}]
        })
    );
    tx.commit().unwrap();
    {
        let tx = db.transaction().unwrap();
        let mut another = stack();
        another.id = "def".into();
        another.region = "us-west-2".into();
        another.resources[0].physical_id = "vo_0000000000000000".into();
        assert_eq!(
            store::insert(&tx, &host, &mut another).unwrap_err().1,
            "The VPC origin name is already in use."
        );
    }
    {
        let tx = db.transaction().unwrap();
        tx.execute(
            "UPDATE aws_cloudfront_vpc_origins SET document=json_set(document,'$.ETag','changed')",
            [],
        )
        .unwrap();
        assert_eq!(
            store::remove_native(&tx, &host, &saved, true)
                .unwrap_err()
                .1,
            "The VPC origin has changed."
        );
    }
    let tx = db.transaction().unwrap();
    let mut missing = r.clone();
    missing.state_parts.clear();
    assert_eq!(
        remove(&tx, &missing).unwrap_err().1,
        "Provide the ETag from GetVpcOrigin in If-Match."
    );
    store::remove_native(&tx, &host, &saved, true).unwrap();
    remove(&tx, &missing).unwrap();
}

#[test]
fn tagged_creation_and_deletion_require_distinct_arn_permissions() {
    let mut db = crate::schema::test_db().unwrap();
    let mut stack = stack();
    let policy=Policy::parse(&serde_json::to_vec(&json!({"Version":"2012-10-17","Statement":[
        {"Effect":"Allow","Action":"cloudfront:CreateVpcOrigin","Resource":"*"},
        {"Effect":"Allow","Action":"cloudfront:GetVpcOrigin","Resource":arn(&stack.resources[0].physical_id)}
    ]})).unwrap()).unwrap();
    let mut identities = Identities::new(&mut db);
    identities.set("creator", &policy).unwrap();
    let creator = identities.snapshot("creator").unwrap();
    assert!(
        store::permissions(&creator, &stack, false)
            .unwrap_err()
            .1
            .contains("cloudfront:TagResource")
    );
    assert!(
        store::permissions(&creator, &stack, true)
            .unwrap_err()
            .1
            .contains("cloudfront:DeleteVpcOrigin")
    );
    stack.resources[0].properties["Tags"] = json!([]);
    store::permissions(&creator, &stack, false).unwrap();
}

#[test]
fn declarations_limit_protocols_ports_and_tags() {
    let s = stack();
    let p = &s.resources[0].properties;
    for (k, v) in [
        ("OriginProtocolPolicy", json!("https-only")),
        ("OriginSSLProtocols", json!(["TLSv1"])),
        ("HTTPPort", json!("65536")),
        ("HTTPSPort", json!("0")),
        ("Arn", json!(ALB.replace("/app/", "/net/"))),
        ("AdditionalConfig", json!("1")),
        ("Name", json!("日".repeat(43))),
    ] {
        let mut raw = p.clone();
        raw["VpcOriginEndpointConfig"][k] = v;
        assert!(
            config(from_json(&raw).object().unwrap(), is_alb).is_err(),
            "{k}"
        );
    }
    for tags in [
        json!({}),
        json!([{"Key":"a","Value":"b","Extra":true}]),
        json!([{"Key":"AWS:k","Value":"v"}]),
        json!([{"Key":"k","Value":""},{"Key":"k","Value":"b"}]),
    ] {
        let mut raw = p.clone();
        raw["Tags"] = tags;
        assert!(config(from_json(&raw).object().unwrap(), is_alb).is_err());
    }
    let mut raw = p.clone();
    raw["VpcOriginEndpointConfig"]["OriginSSLProtocols"] = json!(["TLSv1.2"]);
    raw["VpcOriginEndpointConfig"]["HTTPPort"] = json!("+8080");
    raw["Tags"] = json!([]);
    let (c, tags) = config(from_json(&raw).object().unwrap(), is_alb).unwrap();
    assert!(tags.is_none());
    assert_eq!(c.http_port, 8080);
}
