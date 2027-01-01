//! A stack whose instance runs the engine of its DB instance, with a stand-in
//! for the machine that asks what the service in the image asks.
use super::*;
use crate::{
    cloudformation::{compile, machines::Exchange},
    ec2::{
        machine::engine::Engine,
        network::{PrivateSource, Registry},
    },
    lambda::{Context, Runtime},
};
use http::{Method, Request, Response};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    sync::{Arc, atomic::AtomicU64},
    time::Duration,
};
use tenka_sim_core::{
    Task,
    policy::{ADMINISTRATOR, Identities},
};
use tenka_sim_guest::qga;
use tenka_sim_rules::aws::ec2::web::Refusal;
use time::OffsetDateTime;
use tokio::time::Instant;

const REGION: &str = "us-east-1";

struct Still(AtomicU64);
impl Host for Still {
    fn unix_millis(&self) -> i64 {
        1_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, std::sync::atomic::Ordering::Relaxed) as u8);
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
}

type Script = dyn Fn(&dyn Fn(Method, &str) -> (u16, String)) + Send + Sync;
struct Machine {
    db: Arc<Mutex<Connection>>,
    script: Box<Script>,
}
impl Machines for Machine {
    fn image(&self, _: &str) -> Option<String> {
        unreachable!()
    }
    fn check(&self, i: &Requested) -> std::result::Result<(), String> {
        i.engine.as_ref().map(drop).ok_or_else(String::new)
    }
    fn start(&self, i: &Requested, _: &dyn Fn() -> bool) -> std::result::Result<(), String> {
        let guest = PrivateSource {
            address: "10.99.1.4".parse().unwrap(),
            groups: serde_json::from_value(i.properties["SecurityGroupIds"].clone()).unwrap(),
        };
        let engine = Engine::new(
            self.db.clone(),
            Arc::new(Registry::sqlite(self.db.clone())),
            Arc::new(|| Ok(OffsetDateTime::UNIX_EPOCH)),
            (i.region.clone(), i.stack_id.clone()),
            guest,
            i.engine.clone().unwrap(),
        );
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_time()
            .start_paused(true)
            .build()
            .unwrap();
        runtime.block_on(async {
            let ctx = qga::Context::until(Instant::now() + Duration::from_secs(600));
            (self.script)(&|method, body| {
                let request = Request::builder()
                    .method(method)
                    .body(body.as_bytes().to_vec());
                match engine.serve(&ctx, &request.unwrap()) {
                    Some(reply) => (
                        reply.status().as_u16(),
                        String::from_utf8(reply.into_body()).unwrap(),
                    ),
                    None => (404, String::new()),
                }
            });
            engine.ready(&ctx, &ctx).await.map_err(|e| e.to_string())
        })
    }
    fn stop(&self, _: &Requested) -> std::result::Result<(), String> {
        Ok(())
    }
    fn follow(&self, _: &str, _: &str, _: &mut dyn FnMut()) -> bool {
        unreachable!()
    }
    fn ask(&self, _: Exchange<'_>) -> std::result::Result<Response<Vec<u8>>, Refusal> {
        unreachable!()
    }
}

fn form(source: Value) -> BTreeMap<String, String> {
    let mut rule = json!({"IpProtocol":"tcp","FromPort":5432,"ToPort":5432});
    rule.as_object_mut()
        .unwrap()
        .extend(source.as_object().unwrap().clone());
    let group = |rules: Value| json!({"Type":"AWS::EC2::SecurityGroup","Properties":{"VpcId":{"Ref":"Vpc"},"GroupDescription":"group","SecurityGroupIngress":rules}});
    let subnet = |cidr: &str, zone: &str| json!({"Type":"AWS::EC2::Subnet","Properties":{"VpcId":{"Ref":"Vpc"},"CidrBlock":cidr,"AvailabilityZone":zone}});
    let body = json!({"Resources":{
        "Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.99.0.0/16"}},
        "SubnetA":subnet("10.99.1.0/24", "us-east-1a"),
        "SubnetB":subnet("10.99.2.0/24", "us-east-1b"),
        "Sg":group(json!([])),
        "DbSg":group(json!([rule])),
        "Role":{"Type":"AWS::IAM::Role","Properties":{"AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}}},
        "Profile":{"Type":"AWS::IAM::InstanceProfile","Properties":{"Roles":[{"Ref":"Role"}]}},
        "Zones":{"Type":"AWS::RDS::DBSubnetGroup","Properties":{"DBSubnetGroupDescription":"two zones","SubnetIds":[{"Ref":"SubnetB"},{"Ref":"SubnetA"}]}},
        "Db":{"Type":"AWS::RDS::DBInstance","DeletionPolicy":"Delete","UpdateReplacePolicy":"Delete","Properties":{
            "Engine":"postgres","DBInstanceClass":"db.t3.micro","AllocatedStorage":"20","DBName":"app",
            "MasterUsername":"operator","MasterUserPassword":"not-a-secret","PubliclyAccessible":false,
            "DBSubnetGroupName":{"Ref":"Zones"},"VPCSecurityGroups":[{"Ref":"DbSg"}]}},
        "Node":{"Type":"AWS::EC2::Instance","Properties":{"ImageId":"ami-0123456789abcdef0","InstanceType":"t3.micro",
            "IamInstanceProfile":{"Ref":"Profile"},"SubnetId":{"Ref":"SubnetA"},"SecurityGroupIds":[{"Ref":"Sg"}],"UserData":"YQ=="}},
    },"Outputs":{"Host":{"Value":{"Fn::GetAtt":["Db","Endpoint.Address"]}}}});
    BTreeMap::from([
        ("StackName".into(), "demo".into()),
        ("TemplateBody".into(), body.to_string()),
        ("Capabilities.member.1".into(), "CAPABILITY_IAM".into()),
    ])
}

/// Creates the stack, and returns it with the events of its DB instance.
fn create(
    source: Value,
    script: impl Fn(&dyn Fn(Method, &str) -> (u16, String)) + Send + Sync + 'static,
) -> (Record, Vec<String>) {
    let db = crate::schema::test_db().unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    let db = Arc::new(Mutex::new(db));
    let machine = Machine {
        db: db.clone(),
        script: Box::new(script),
    };
    let host = Still(AtomicU64::new(1));
    let id = {
        let mut db = db.lock().unwrap();
        let tx = db.transaction().unwrap();
        let admin = Identities::snapshot_in(&tx, ADMINISTRATOR).unwrap();
        compile::create(&tx, &host, Some(&machine), &admin, REGION, &form(source)).unwrap();
        tx.commit().unwrap();
        db.query_row("SELECT id FROM aws_cfn_stacks", [], |r| {
            r.get::<_, String>(0)
        })
        .unwrap()
    };
    let context = Context {
        runtime: &Runtime::default(),
        state: &db,
        host: &host,
        principal: ADMINISTRATOR,
        sequence: &AtomicU64::new(0),
        key: None,
        bound: false,
    };
    drive(&context, Some(&machine), &id, || false).unwrap();
    let db = db.lock().unwrap();
    let mut events = db
        .prepare("SELECT status||' '||reason FROM aws_cfn_events WHERE logical_id='Db' ORDER BY sequence")
        .unwrap();
    let events = events.query_map([], |r| r.get(0)).unwrap();
    let events = events.collect::<rusqlite::Result<_>>().unwrap();
    (load(&db, &id).unwrap().unwrap(), events)
}

#[test]
fn the_machine_runs_the_engine_of_the_stack_and_gets_its_password_once() {
    let (stack, events) = create(json!({"SourceSecurityGroupId":{"Ref":"Sg"}}), |ask| {
        let (status, body) = ask(Method::GET, "");
        assert_eq!(status, 200);
        let settings: Value = serde_json::from_str(&body).unwrap();
        let endpoint = settings["Endpoint"].as_str().unwrap();
        assert!(endpoint.ends_with(".us-east-1.rds.simulator.invalid"));
        assert_eq!(
            settings,
            json!({"Address":"10.99.2.6","Endpoint":endpoint,"Port":5432,"Reachable":true,
                "Database":"app","Username":"operator","Password":"not-a-secret"})
        );
        assert_eq!(ask(Method::PUT, "{").0, 400);
        assert_eq!(ask(Method::PUT, r#"{"Version":"16.1"}"#).0, 500);
        assert_eq!(ask(Method::DELETE, "").0, 405);
        assert_eq!(ask(Method::PUT, r#"{"Version":"15.19"}"#).0, 204);
        assert_eq!(ask(Method::GET, "").0, 404);
        assert_eq!(ask(Method::PUT, r#"{"Version":"15.19"}"#).0, 404);
    });
    assert_eq!(stack.status, "CREATE_COMPLETE", "{}", stack.status_reason);
    assert!(stack.outputs["Host"].ends_with(".rds.simulator.invalid"));
    assert_eq!(events, ["CREATE_IN_PROGRESS ", "CREATE_COMPLETE "]);
}

#[test]
fn a_machine_without_an_engine_fails_with_its_stack() {
    let (stack, events) = create(json!({"CidrIp":"10.99.2.0/24"}), |ask| {
        // The security group does not let the instance in.
        assert!(ask(Method::GET, "").1.contains(r#""Reachable":false"#));
        assert_eq!(ask(Method::PUT, r#"{"Version":"16.1"}"#).0, 500);
    });
    assert_eq!(stack.status, "ROLLBACK_COMPLETE");
    assert_eq!(
        events[..2],
        [
            "CREATE_IN_PROGRESS ",
            "CREATE_FAILED The virtual machine of the stack reported no database engine."
        ]
    );
}
