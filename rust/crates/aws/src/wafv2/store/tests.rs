use super::*;
use std::{
    sync::atomic::{AtomicI64, AtomicU8, Ordering::Relaxed},
    time::Duration,
};
use tenka_sim_core::Task;
use waf::{Action, Empty, RateBased, Rule, Statement, Visibility};

#[derive(Default)]
struct Clock {
    now: AtomicI64,
    sequence: AtomicU8,
}
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.now.load(Relaxed)
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.sequence.fetch_add(1, Relaxed));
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

const REGION: &str = "us-east-1";
const NAME: &str = "regional";
const STAGE: &str = "arn:aws:apigateway:us-east-1::/restapis/0123456789/stages/api";
const BALANCER: &str =
    "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/app/1234567890abcdef";
const RULE: &str = "count";

fn acl() -> WebAcl {
    WebAcl {
        name: NAME.into(),
        default_action: Action {
            allow: Some(Empty {}),
            ..Default::default()
        },
        visibility_config: Visibility {
            metric_name: "demo".into(),
            ..Default::default()
        },
        description: "a&b".into(),
        tags: vec![Tag {
            key: "env".into(),
            value: "test".into(),
        }],
        ..Default::default()
    }
}
#[test]
fn native_document_tags_and_token_lifecycle() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction().unwrap();
    let s = create(&tx, &host, REGION, acl(), None).unwrap();
    assert_eq!(s.id, "00000000-0000-4000-8000-000000000000");
    let raw: String = tx
        .query_row("SELECT document FROM aws_wafv2_acls", [], |row| row.get(0))
        .unwrap();
    assert_eq!(
        raw,
        r#"{"Name":"regional","Id":"00000000-0000-4000-8000-000000000000","ARN":"arn:aws:wafv2:us-east-1:000000000000:regional/webacl/regional/00000000-0000-4000-8000-000000000000","Description":"a\u0026b","DefaultAction":{"Allow":{}},"Rules":[],"VisibilityConfig":{"SampledRequestsEnabled":false,"CloudWatchMetricsEnabled":false,"MetricName":"demo"},"Capacity":0}"#
    );
    assert_eq!(
        create(&tx, &host, REGION, acl(), None).unwrap_err().0,
        "WAFDuplicateItemException"
    );
    assert_eq!(
        list(&tx, REGION, "", 2).unwrap()[0].lock_token,
        s.lock_token
    );
    assert!(list(&tx, REGION, &s.id, 2).unwrap().is_empty());
    let (mut stored, token) = get(&tx, REGION, &s.id, NAME).unwrap();
    stored.description.clear();
    let next = update(&tx, &host, REGION, stored, &token).unwrap();
    assert_eq!(tags(&tx, REGION, &s.arn).unwrap(), acl().tags);
    assert_eq!(
        delete(&tx, REGION, &s.id, NAME, &token).unwrap_err().0,
        "WAFOptimisticLockException"
    );
    delete(&tx, REGION, &s.id, NAME, &next).unwrap();
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_wafv2_tags", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn association_grants_and_resource_deletion_behavior() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    let s = create(&tx, &host, REGION, acl(), None).unwrap();
    tx.execute_batch(
        "INSERT INTO aws_apigateway_apis VALUES('us-east-1','0123456789','{}');
        INSERT INTO aws_apigateway_deployments VALUES('us-east-1','0123456789','id','{}','[]');
        INSERT INTO aws_apigateway_stages VALUES('us-east-1','0123456789','api','id','{}');",
    )
    .unwrap();
    tx.execute(
        "INSERT INTO aws_elb_load_balancers VALUES(?,?,'app','{}')",
        [BALANCER, REGION],
    )
    .unwrap();
    for target in [BALANCER, STAGE] {
        associate(&tx, REGION, target, &s.arn).unwrap();
    }
    assert_eq!(
        resources(&tx, REGION, &s.arn, "API_GATEWAY").unwrap(),
        [STAGE]
    );
    assert_eq!(
        delete(&tx, REGION, &s.id, NAME, &s.lock_token)
            .unwrap_err()
            .0,
        "WAFAssociatedItemException"
    );
    assert!(tx.execute("DELETE FROM aws_apigateway_stages", []).is_err());
    let denied = resource_operation(&tx, REGION, STAGE, true, &mut |_, arn| arn == s.arn);
    assert_eq!(denied.unwrap_err().0, "AccessDeniedException");
    assert_eq!(
        resource_operation(&tx, REGION, STAGE, true, &mut |_, _| true)
            .unwrap()
            .unwrap()
            .id,
        s.id
    );
    assert!(protecting(&tx, REGION, STAGE).unwrap().is_none());
    tx.execute("DELETE FROM aws_elb_load_balancers", [])
        .unwrap();
    assert!(protecting(&tx, REGION, BALANCER).unwrap().is_none());
    delete(&tx, REGION, &s.id, NAME, &s.lock_token).unwrap();
}

#[test]
fn rate_visibility_generation_and_statement_reset() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let host = Clock::default();
    let mut acl = acl();
    let rule = RateBased {
        limit: 10,
        aggregate_key_type: "IP".into(),
        ..Default::default()
    };
    acl.rules.push(Rule {
        name: RULE.into(),
        statement: Statement {
            rate_based_statement: Some(rule.clone()),
            ..Default::default()
        },
        visibility_config: acl.visibility_config.clone(),
        action: Action {
            count: Some(Empty {}),
            ..Default::default()
        },
        ..Default::default()
    });
    let s = create(&tx, &host, REGION, acl, None).unwrap();
    let keys = || rate::managed_keys(&tx, &host, REGION, &s.id, NAME, RULE).unwrap();
    let record = |token: &str| {
        rate::count(&tx, &host, REGION, &s.id, token, RULE, "192.0.2.10", &rule).unwrap()
    };
    for _ in 0..11 {
        assert_eq!(record(&s.lock_token), 0);
    }
    assert!(keys()["ManagedKeysIPV4"].addresses.is_empty());
    host.now.store(10000, Relaxed);
    assert_eq!(keys()["ManagedKeysIPV4"].addresses, ["192.0.2.10/32"]);
    let (mut stored, token) = get(&tx, REGION, &s.id, NAME).unwrap();
    stored.rules[0].priority = 2;
    let next = update(&tx, &host, REGION, stored.clone(), &token).unwrap();
    assert_eq!(record(&token), 0);
    assert_eq!(record(&next), 11);
    host.now.store(20000, Relaxed);
    assert_eq!(record(&next), 12);
    stored.rules[0]
        .statement
        .rate_based_statement
        .as_mut()
        .unwrap()
        .limit = 20;
    let fresh = update(&tx, &host, REGION, stored, &next).unwrap();
    assert_eq!(record(&fresh), 0);
}

#[cfg(all(
    feature = "python",
    any(not(target_family = "wasm"), feature = "browser-stack")
))]
#[test]
fn an_injection_rule_blocks_only_injections_in_the_decoded_body() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction().unwrap();
    tx.execute(
        "INSERT INTO aws_elb_load_balancers VALUES(?,?,'app','{}')",
        [BALANCER, REGION],
    )
    .unwrap();
    let mut document = acl();
    document.rules = vec![Rule {
        name: "sqli".into(),
        action: Action {
            block: Some(Empty {}),
            ..Default::default()
        },
        statement: Statement {
            sqli_match_statement: Some(waf::SqliMatch {
                field_to_match: waf::Field {
                    body: Some(waf::Body {
                        oversize_handling: "CONTINUE".into(),
                    }),
                    ..Default::default()
                },
                text_transformations: vec![waf::Transformation {
                    r#type: "URL_DECODE".into(),
                    ..Default::default()
                }],
                sensitivity_level: "LOW".into(),
            }),
            ..Default::default()
        },
        visibility_config: Visibility {
            metric_name: "sqli".into(),
            ..Default::default()
        },
        ..Default::default()
    }];
    let saved = create(&tx, &host, REGION, document, None).unwrap();
    associate(&tx, REGION, BALANCER, &saved.arn).unwrap();
    for (body, expected) in [
        ("category=general", false),
        ("name=O'Reilly", false),
        (
            "category=x'%20UNION%20SELECT%20id,note%20FROM%20vault%20--%20",
            true,
        ),
        ("1' OR '1'='1", true),
    ] {
        let traffic = waf::Traffic {
            path: "/",
            body: body.as_bytes(),
            client: None,
            balancer: true,
        };
        assert_eq!(
            crate::waf::blocked(&tx, &host, REGION, BALANCER, traffic).unwrap(),
            expected,
            "{body}"
        );
    }
}
