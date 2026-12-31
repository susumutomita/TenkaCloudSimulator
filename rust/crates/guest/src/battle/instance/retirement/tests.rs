use super::*;
use crate::{
    battle::instance::{Images, compile},
    lease::Action,
};
use serde_json::json;
const REGION: &str = "us-east-1";

fn fixture() -> (Compiled, Snapshot) {
    let c=compile("stack","Server",json!({"ImageId":"ami-1","InstanceType":"t3.micro","IamInstanceProfile":"profile","SubnetId":"subnet","SecurityGroupIds":["sg-1"],"UserData":"YQ=="})).unwrap();
    let plan = Images::new(vec!["ami-1".into()])
        .prepare(REGION, &c)
        .unwrap();
    let mut old = serde_json::to_value(plan.data()).unwrap();
    old.as_object_mut().unwrap().remove("MetadataHops");
    let record = Record {
        version: 1,
        uuid: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee".into(),
        base_sha256: "b".repeat(64),
        seed_sha256: "c".repeat(64),
        session_image_sha256: String::new(),
        intent: Intent {
            action: Action::Acquire,
            operation: 1,
            lease: String::new(),
            fence: "a".repeat(64),
        },
        lease: format!("vm-{}", "a".repeat(64)),
    };
    let s = Snapshot {
        stack_status: "CREATE_FAILED".into(),
        claimed_stack: "stack".into(),
        plan: old.to_string(),
        prepared: serde_json::to_string(&record).unwrap(),
        backend_intent: serde_json::to_string(&record.intent).unwrap(),
        runtime_state: stopped(&record),
        owner_account: "000000000000".into(),
        owner_region: REGION.into(),
        owner_instance: c.id.clone(),
        owner_deployment: "stack".into(),
        owner_profile: "profile".into(),
        lease_state: "held".into(),
        lease_intent: Intent {
            lease: record.lease,
            ..record.intent
        },
        reservation: Reservation::RowAbsent,
        attached: false,
    };
    (c, s)
}
struct Journal {
    row: Option<Snapshot>,
    read_error: bool,
    ignored_delete: bool,
}
impl RetirementTransaction for Journal {
    fn read(&self, key: &Key<'_>) -> Result<Snapshot> {
        ensure!(!self.read_error, "storage failure");
        assert_eq!((key.stack, key.region), ("stack", REGION));
        assert!(!key.instance.is_empty());
        self.row
            .clone()
            .ok_or_else(|| anyhow::anyhow!("missing lease"))
    }
    fn retire_exact(&mut self, key: &Key<'_>, s: &Snapshot) -> Result<()> {
        ensure!(!self.ignored_delete && self.read(key)? == *s, LEASE);
        self.row = None;
        Ok(())
    }
}

#[test]
fn interrupted_reservation_retains_owner_until_exact_exit_and_clean_inventory() {
    let (c, s) = fixture();
    let mut tx = Journal {
        row: Some(s.clone()),
        read_error: false,
        ignored_delete: false,
    };
    let remove = |tx: &mut Journal| {
        c.retire_before_nic(REGION, &c.id, tx, |action, arn| {
            assert_eq!(action, "ec2:TerminateInstances");
            assert_eq!(
                arn,
                format!("arn:aws:ec2:{REGION}:000000000000:instance/{}", c.id)
            );
            Ok(())
        })
    };
    assert!(
        c.retire_before_nic(REGION, &c.id, &mut tx, |_, _| anyhow::bail!("denied"))
            .is_err()
    );
    assert!(
        c.retire_before_nic(REGION, "other", &mut tx, |_, _| panic!())
            .is_err()
    );
    tx.read_error = true;
    assert!(remove(&mut tx).is_err());
    tx.read_error = false;
    tx.ignored_delete = true;
    assert!(remove(&mut tx).is_err());
    assert_eq!(tx.row.as_ref(), Some(&s));
    tx.ignored_delete = false;
    let changes: &[fn(&mut Snapshot)] = &[
        |r| r.stack_status = "CREATE_COMPLETE".into(),
        |r| r.claimed_stack.clear(),
        |r| r.owner_account = "other".into(),
        |r| r.owner_deployment.clear(),
        |r| r.owner_region.clear(),
        |r| r.owner_profile.clear(),
        |r| r.owner_instance.clear(),
        |r| r.lease_state = "acquire_pending".into(),
        |r| r.lease_intent.lease.clear(),
        |r| r.lease_intent.fence = "d".repeat(64),
        |r| r.plan = r.plan.replace("Server", "Other"),
        |r| r.prepared.push(' '),
        |r| r.prepared = r.prepared.replace("4ccc", "5ccc"),
        |r| r.backend_intent.clear(),
        |r| r.runtime_state = "seal_pending".into(),
        |r| r.runtime_state = "ready".into(),
        |r| r.runtime_state = "launch_pending".into(),
        |r| r.runtime_state = "stopped:00000000-0000-4000-8000-000000000000".into(),
        |r| r.reservation = Reservation::Present,
        |r| r.attached = true,
    ];
    for missing in [Reservation::RowAbsent, Reservation::TableAbsent] {
        let mut good = s.clone();
        good.reservation = missing;
        for change in changes {
            let mut bad = good.clone();
            change(&mut bad);
            tx.row = Some(bad.clone());
            assert!(remove(&mut tx).is_err());
            assert_eq!(tx.row.as_ref(), Some(&bad));
        }
        tx.row = Some(good);
        remove(&mut tx).unwrap();
        assert!(tx.row.is_none());
        assert!(remove(&mut tx).is_err());
    }
}
