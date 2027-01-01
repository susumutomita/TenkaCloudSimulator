use super::*;
use rusqlite::Connection;
use serde_json::json;
use std::sync::Mutex;
use tenka_sim_guest::{
    battle::instance::{Images, compile},
    lease::{Action, Intent},
};

#[derive(Clone)]
pub(super) struct Source {
    pub network: Arc<network::Lease>,
    pub nic: Descriptor,
    pub issued: Issuance,
    sealed: Arc<AtomicBool>,
}
impl Receipt for Source {
    fn ready(&self) -> bool {
        !self.sealed.load(Ordering::SeqCst)
    }
    fn issuance(&self) -> Option<Issuance> {
        Some(self.issued.clone())
    }
    fn resource(&self) -> Option<Resource> {
        Some(Resource {
            network: self.network.clone(),
            descriptor: self.nic.clone(),
            issuance: self.issued.clone(),
            sealed: self.sealed.clone(),
        })
    }
}

pub(super) struct Fixture {
    pub runtime: Arc<()>,
    pub attempt_runtime: Arc<()>,
    pub revoked: bool,
    pub plan: Plan,
    pub db: Database,
    pub source: Arc<Source>,
    pub registry: network::Registry,
    pub network: Arc<network::Lease>,
    pub ctx: Context,
    pub snapshot: Arc<Mutex<Snapshot>>,
}
impl Live<Source> for Fixture {
    type Runtime = ();
    fn with_attempt(
        &self,
        owner: &Owner,
        inspect: impl FnOnce(Retained<'_, Self::Runtime, Source>) -> Result<()>,
    ) -> Result<()> {
        assert_eq!(owner.deployment, "stack");
        inspect(Retained {
            runtime: &self.runtime,
            database: &self.db,
            network_database: &self.db,
            registry: &self.registry,
            command_runtime: &self.runtime,
            attempt_runtime: &self.attempt_runtime,
            revoked: self.revoked,
            logical: "Machine",
            physical: &self.plan.data().instance_id,
            plan: &self.plan,
            target_plan: &self.plan,
            source: &self.source,
            network: &self.network,
            backend_network: &self.source.network,
            backend_owner: &self.source.issued.lease.owner,
            current: &|| true,
        })
    }
}
impl Fixture {
    pub fn verify(&self) -> Result<()> {
        verify(&self.ctx, &self.db, &self.source, self, None)
    }
    pub fn change(&self, sql: &str) {
        assert_eq!(self.db.lock().unwrap().execute(sql, []).unwrap(), 1);
    }
}
pub(super) fn fixture(public: bool) -> Fixture {
    let ctx = Context::default();
    let compiled=compile("stack","Machine",json!({"ImageId":"ami-1","InstanceType":"t3.micro","IamInstanceProfile":"profile","SubnetId":"sub","SecurityGroupIds":["sg"],"UserData":"YQ=="})).unwrap();
    let plan = Images::new(vec!["ami-1".into()])
        .prepare("us-east-1", &compiled)
        .unwrap();
    let owner = Owner {
        account: lease::ACCOUNT.into(),
        region: "us-east-1".into(),
        deployment: "stack".into(),
        instance: plan.data().instance_id.clone(),
        ..Owner::default()
    };
    let held = lease::Lease {
        owner: owner.clone(),
        intent: Intent {
            action: Action::Acquire,
            fence: "1".repeat(64),
            operation: 1,
            lease: "active".into(),
        },
        state: State::Held,
    };
    let snapshot = Arc::new(Mutex::new(Snapshot {
        region: owner.region.clone(),
        stack_id: owner.deployment.clone(),
        vpc_id: "vpc".into(),
        subnet_id: "sub".into(),
        subnet_cidr: "10.0.1.0/24".into(),
        gateway_ipv4: "10.0.1.1".into(),
        security_group_ids: vec!["sg".into()],
        seal: "a".repeat(64),
        public_route: public,
        ingress: vec![network::Ingress {
            protocol: "tcp".into(),
            from_port: 22,
            to_port: 22,
            ..Default::default()
        }],
        ..Default::default()
    }));
    let read = snapshot.clone();
    let registry = network::Registry::new(move |_, _| Ok(read.lock().unwrap().clone()));
    let network = Arc::new(
        registry
            .actor(&owner.region, &owner.deployment)
            .lease(&ctx, "sub", &["sg".into()], true, || {})
            .unwrap(),
    );
    let (mut nic, _) = nic::descriptor(
        &owner.account,
        &owner.deployment,
        &owner.instance,
        "10.0.1.0/24",
        "10.0.1.1",
        [("tcp", 22, 22)],
    )
    .unwrap();
    nic.binding.backend_incarnation = [7; 32];
    let issued = Issuance {
        lease: held.clone(),
        backend_incarnation: [7; 32],
        policy_generation: digest(&coordinator::descriptor(&nic).unwrap()).unwrap(),
    };
    let source = Arc::new(Source {
        network: network.clone(),
        nic,
        issued,
        sealed: Arc::default(),
    });
    let db = Connection::open_in_memory().unwrap();
    for stmt in include_str!("../../../../../../generated/schema/default.sql")
        .lines()
        .filter(|s| {
            s.starts_with("CREATE TABLE aws_cfn_stacks(")
                || s.starts_with("CREATE TABLE aws_cfn_ownership(")
        })
    {
        db.execute_batch(stmt).unwrap();
    }
    db.execute_batch(include_str!(
        "../../../../../../generated/schema/source-aws_ec2_guest_leases.sql"
    ))
    .unwrap();
    db.execute_batch(include_str!(
        "../../../../../../generated/schema/source-aws_ec2_instance_runtime.sql"
    ))
    .unwrap();
    db.execute(
        "INSERT INTO aws_ec2_guest_leases VALUES(?,?,?,?,?)",
        params![
            owner.account,
            owner.region,
            owner.instance,
            lease::canonical(&held).unwrap(),
            "active"
        ],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_ec2_instance_runtime VALUES(?,?,?,?,'ready')",
        params![
            owner.region,
            owner.deployment,
            owner.instance,
            plan.canonical()
        ],
    )
    .unwrap();
    let doc = json!({"Region":owner.region,"ID":owner.deployment,"Status":"CREATE_COMPLETE","Resources":[{"Type":"AWS::EC2::Instance","LogicalID":"Machine","PhysicalID":owner.instance}]});
    db.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,'name',?,?)",
        params![owner.region, owner.deployment, doc.to_string()],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_cfn_ownership VALUES('ec2-instance:us-east-1','AWS::EC2::Instance',?,?)",
        params![owner.instance, owner.deployment],
    )
    .unwrap();
    let runtime = Arc::new(());
    Fixture {
        attempt_runtime: runtime.clone(),
        runtime,
        revoked: false,
        db: Arc::new(Mutex::new(db)),
        source,
        network,
        plan,
        registry,
        ctx,
        snapshot,
    }
}
