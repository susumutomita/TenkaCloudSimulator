use super::*;
use serde_json::json;
use std::time::Duration;
use tenka_sim_core::{Task, policy::Identities};

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        assert!(buf.is_empty());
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

fn record() -> Record {
    Record {
        id: "abc".into(),
        name: "internal".into(),
        region: "us-east-1".into(),
        ..Default::default()
    }
}

#[test]
fn declarations_supply_attributes_without_allocating_random_ids() {
    let stack = record();
    let mut attrs = BTreeMap::new();
    let lb = compile(
        &stack,
        "MyLongBalancerName",
        LB,
        &json!({"Type":"network","Tags":[{"Key":"team","Value":"east"}]}),
        &mut attrs,
    )
    .unwrap();
    assert_eq!(
        attrs["MyLongBalancerName.LoadBalancerFullName"],
        "net/interna-MyLongBalan-06414061452c/211671ed2c245c5e"
    );
    assert_eq!(lb, attrs["MyLongBalancerName.LoadBalancerArn"]);
    let tg = compile(
        &stack,
        "Pool",
        GROUP,
        &json!({"Protocol":"TCP","Port":80,"TargetType":"alb","VpcId":"vpc-12345678"}),
        &mut attrs,
    )
    .unwrap();
    assert!(tg.ends_with(&attrs["Pool.TargetGroupFullName"]));
    let listener=compile(&stack,"Listen",LISTENER,&json!({"Protocol":"TCP","Port":80,"LoadBalancerArn":lb,"DefaultActions":[{"Type":"forward","TargetGroupArn":tg}]}),&mut attrs).unwrap();
    assert_eq!(listener, attrs["Listen.ListenerArn"]);
}
#[test]
fn reject_property_aliases_and_non_instance_registration() {
    let stack = record();
    for (p, msg) in [
        (
            json!({"TargetType":"lambda","Tags.member.1.Key":"team"}),
            "unsupported property Tags.member.1.Key",
        ),
        (
            json!({"TargetType":"lambda","Tags":[{"member":"a"}]}),
            "unsupported property member",
        ),
        (
            json!({"TargetType":"lambda","Targets":null}),
            "unsupported value of Targets",
        ),
        (
            json!({"TargetType":"lambda","Targets":[{"Id":"function"}]}),
            "a target group of a stack can only register an instance; register a Lambda function or a load balancer through the API",
        ),
    ] {
        assert_eq!(
            compile(&stack, "Pool", GROUP, &p, &mut BTreeMap::new())
                .unwrap_err()
                .1,
            msg
        );
    }
    let p = json!({"Protocol":"HTTP","Port":80,"VpcId":"vpc-12345678","Targets":[{"Id":"i-0123456789abcdef0","Port":8080}]});
    let Declared::Group(_, target) = read(&stack, "Pool", GROUP, &p).unwrap() else {
        panic!()
    };
    assert_eq!(target.as_deref(), Some("i-0123456789abcdef0:8080"));
}

#[test]
fn stack_ownership_and_native_resources_share_rollback() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let stack = record();
    crate::cfn::records::insert(&tx, &stack).unwrap();
    let properties = json!({"TargetType":"lambda"});
    let group = Resource {
        logical_id: "Pool".into(),
        kind: GROUP.into(),
        physical_id: compile(&stack, "Pool", GROUP, &properties, &mut BTreeMap::new()).unwrap(),
        properties,
        ..Default::default()
    };
    let absent = Identities::snapshot_in(&tx, "unknown").unwrap();
    assert_eq!(
        permissions(&absent, &stack, &group, false).unwrap_err().1,
        format!(
            "Identity policy does not allow elasticloadbalancing:CreateTargetGroup on {}.",
            group.physical_id
        )
    );
    create(&tx, &Fixture, &stack, &group).unwrap();
    assert_eq!(
        create(&tx, &Fixture, &stack, &group).unwrap_err().0,
        "AlreadyExistsException"
    );
    assert!(removed(&tx, &stack, &group).is_err());
    free(&tx, &stack, &group).unwrap();
    remove(&tx, &Fixture, &stack, &group).unwrap();
    removed(&tx, &stack, &group).unwrap();
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_cfn_ownership", [], |row| row
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn undeclared_consumers_prevent_stack_removal() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    let mut stack = record();
    let lb = Resource {
        kind: LB.into(),
        physical_id: "lb".into(),
        ..Default::default()
    };
    tx.execute(
        "INSERT INTO aws_elb_load_balancers VALUES('lb','us-east-1','app','{}')",
        [],
    )
    .unwrap();
    tx.execute(
        "INSERT INTO aws_ec2_endpoint_refs(owner,balancer) VALUES('endpoint','lb')",
        [],
    )
    .unwrap();
    assert_eq!(
        free(&tx, &stack, &lb).unwrap_err().1,
        "lb is in use by endpoint, and this stack does not declare that use. Delete or detach that first."
    );
    stack.resources.push(Resource {
        physical_id: "endpoint".into(),
        ..Default::default()
    });
    free(&tx, &stack, &lb).unwrap();
}
