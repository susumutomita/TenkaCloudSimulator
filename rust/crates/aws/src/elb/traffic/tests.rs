//! The way of a load balancer into an instance, with a stand-in for the machine.
use super::*;
use crate::{cloudformation::machines::Requested, elb::*};
use rusqlite::params;
use serde_json::{Value, json};
use std::sync::{Mutex, atomic::AtomicU64};
use tenka_sim_core::Task;

const REGION: &str = "us-east-1";
const ID: &str = "i-0123456789abcdef0";

struct Still;
impl Host for Still {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, _: &mut [u8]) -> std::result::Result<(), String> {
        unreachable!()
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
}

/// Keeps what it was asked, and answers 200 on its port only.
#[derive(Default)]
struct Machine(Mutex<Vec<String>>);
impl Machines for Machine {
    fn image(&self, _: &str) -> Option<String> {
        unreachable!()
    }
    fn check(&self, _: &Requested) -> std::result::Result<(), String> {
        unreachable!()
    }
    fn start(&self, _: &Requested, _: &dyn Fn() -> bool) -> std::result::Result<(), String> {
        unreachable!()
    }
    fn stop(&self, _: &Requested) -> std::result::Result<(), String> {
        unreachable!()
    }
    fn follow(&self, _: &str, _: &str, _: &mut dyn FnMut()) -> bool {
        unreachable!()
    }
    fn ask(&self, e: Exchange<'_>) -> std::result::Result<Reply, Refusal> {
        let (source, r) = (e.source.unwrap(), e.request);
        let mut headers: Vec<_> = r.headers().iter().collect();
        headers.sort_by_key(|(name, _)| name.as_str());
        self.0.lock().unwrap().push(format!(
            "{}:{} from {} {:?} in {:?}: {} {} {headers:?}",
            e.instance,
            e.port,
            source.address,
            source.groups,
            e.limit,
            r.method(),
            r.uri(),
        ));
        match e.port {
            8080 => Ok(Response::new(b"hi".to_vec())),
            _ => Err(Refusal::Closed),
        }
    }
}

fn put(db: &Connection, table: &str, values: &[&dyn rusqlite::ToSql]) {
    let marks = vec!["?"; values.len()].join(",");
    db.execute(&format!("INSERT INTO {table} VALUES({marks})"), values)
        .unwrap();
}
fn stored(value: &Value) -> String {
    value.to_string()
}

#[test]
fn an_instance_is_reached_from_the_interface_in_its_zone() {
    let db = crate::schema::test_db().unwrap();
    for (id, cidr, zone) in [("s-a", "10.0.1.0/24", "a"), ("s-b", "10.0.2.0/24", "b")] {
        let subnet = json!({"Region":REGION,"ID":id,"Kind":"AWS::EC2::Subnet","VPCID":"vpc",
            "StackID":"stack","CIDR":cidr,"AvailabilityZone":zone,"Revision":1});
        db.execute("INSERT INTO aws_ec2_network_resources(region,id,stack_id,kind,document,revision) VALUES(?,?,'stack','AWS::EC2::Subnet',?,1)",params![REGION,id,stored(&subnet)]).unwrap();
    }
    let kind = "AWS::EC2::Instance";
    let stack = json!({"ID":"stack","Region":REGION,"Resources":[
        {"Type":kind,"PhysicalID":ID,"Properties":{"SubnetId":"s-b"}}]});
    put(
        &db,
        "aws_cfn_stacks",
        params![REGION, "one", "stack", stored(&stack)],
    );
    let namespace = format!("ec2-instance:{REGION}");
    put(
        &db,
        "aws_cfn_ownership",
        params![namespace, kind, ID, "stack"],
    );

    let arn = load_balancer_arn(REGION, "web", "0123456789abcdef", "");
    let balancer = LoadBalancer {
        arn: arn.clone(),
        name: "web".into(),
        region: REGION.into(),
        subnets: vec!["s-a".into(), "s-b".into()],
        subnet_zones: [("s-a", "a"), ("s-b", "b")]
            .map(|(k, v)| (k.into(), v.into()))
            .into(),
        security_groups: vec!["sg-web".into()],
        vpc_id: "vpc".into(),
        ..Default::default()
    };
    put(
        &db,
        "aws_elb_load_balancers",
        params![arn, REGION, "web", encode(&balancer)],
    );
    let mut groups = Vec::new();
    for port in [8080, 9090] {
        let group = target_group_arn(REGION, &format!("g{port}"), "0123456789abcdef");
        let tg = TargetGroup {
            arn: group.clone(),
            name: format!("g{port}"),
            region: REGION.into(),
            kind: "instance".into(),
            vpc_id: "vpc".into(),
            port,
            health: Health {
                enabled: true,
                path: "/up?x=1".into(),
                matcher: "200".into(),
                interval: 30,
                timeout: 5,
                healthy: 5,
                unhealthy: 1,
            },
            ..Default::default()
        };
        put(
            &db,
            "aws_elb_target_groups",
            params![group, REGION, tg.name, encode(&tg), 1, 1],
        );
        let listener = Listener {
            arn: format!("l{port}"),
            load_balancer_arn: arn.clone(),
            region: REGION.into(),
            protocol: "HTTP".into(),
            port,
            action: Action {
                kind: "forward".into(),
                target_group_arn: group.clone(),
                ..Default::default()
            },
            ..Default::default()
        };
        put(
            &db,
            "aws_elb_listeners",
            params![listener.arn, REGION, arn, port, group, encode(&listener)],
        );
        put(
            &db,
            "aws_elb_targets",
            params![group, format!("{ID}:{port}"), 1, "initial", "", "", 0, 0, 0],
        );
        groups.push(group);
    }

    let (state, runtime, sequence) = (Mutex::new(db), Default::default(), AtomicU64::new(0));
    let functions = Context {
        runtime: &runtime,
        sequence: &sequence,
        state: &state,
        host: &Still,
        principal: "",
        bound: false,
        key: None,
    };
    let machine = Machine::default();
    let asked = || std::mem::take(&mut *machine.0.lock().unwrap());
    let mut targets = Targets {
        functions: &functions,
        machines: Some(&machine),
    };
    let ask = |targets, port: u16| {
        let request = Request::get(format!("/_elb/{REGION}/web/{port}/a%2Fb?q"))
            .header("host", "127.0.0.1:1")
            .header("x-simulator-host", "shop.test")
            .header("x-simulator-source-address", "203.0.113.7:50000")
            .header("x-forwarded-for", "192.0.2.1")
            .header("x-forwarded-port", "1")
            .body(Vec::new())
            .unwrap();
        traffic(targets, request).status().as_u16()
    };
    assert_eq!(ask(targets, 8080), 200);
    assert_eq!(
        asked(),
        [format!(
            r#"{ID}:8080 from 10.0.2.5 ["sg-web"] in 8s: GET /a%2Fb?q [("host", "shop.test"), ("x-forwarded-for", "192.0.2.1, 203.0.113.7"), ("x-forwarded-port", "8080"), ("x-forwarded-proto", "http")]"#
        )]
    );
    assert_eq!(ask(targets, 9090), 504);
    asked();

    sweep(targets, || false).unwrap();
    assert_eq!(
        asked()[0],
        format!(
            r#"{ID}:8080 from 10.0.2.5 ["sg-web"] in 5s: GET /up?x=1 [("host", "10.0.2.4:8080"), ("user-agent", "ELB-HealthChecker/2.0")]"#
        )
    );
    let health = |group: &str| -> (String, String) {
        let sql = "SELECT state,reason FROM aws_elb_targets WHERE target_group=?";
        let read = |r: &rusqlite::Row<'_>| Ok((r.get(0)?, r.get(1)?));
        state.lock().unwrap().query_row(sql, [group], read).unwrap()
    };
    assert_eq!(health(&groups[0]), ("healthy".into(), String::new()));
    assert_eq!(
        health(&groups[1]),
        ("unhealthy".into(), "Target.Timeout".into())
    );
    targets.machines = None;
    assert_eq!(ask(targets, 8080), 503);
}
