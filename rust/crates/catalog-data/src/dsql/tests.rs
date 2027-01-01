use super::{
    lifecycle::{Progress, advance, schedule, set},
    policy::{Caller, denials, locks},
};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields};
use time::{Duration, macros::datetime};

/// A cluster that nobody asks about for a long time passes every step at once,
/// each at its own time.
#[test]
fn steps_that_are_due_are_applied_in_order() {
    let now = datetime!(2027-01-01 00:00 UTC);
    let mut cluster = Fields::new();
    set(&mut cluster, "status", "PENDING_DELETE");
    schedule(&mut cluster, now, "DELETING");
    let at = |seconds| now + Duration::seconds(seconds);
    let mut waiting = cluster.clone();
    assert_eq!(advance(&mut waiting, at(1)), Progress::Same);
    assert_eq!(advance(&mut waiting, at(3)), Progress::Changed);
    assert_eq!(text(&waiting, "status"), "DELETING");
    assert_eq!(advance(&mut waiting, at(3)), Progress::Same);
    assert_eq!(advance(&mut waiting, at(4)), Progress::Gone);
    assert_eq!(advance(&mut cluster, at(4)), Progress::Gone);
    let mut old = Fields::new();
    set(&mut old, "status", "CREATING");
    assert_eq!(advance(&mut old, now), Progress::Changed);
    assert_eq!(text(&old, "status"), "ACTIVE");
}

#[test]
fn a_policy_locks_out_only_the_caller_that_it_denies_both_actions() {
    let arn = "arn:aws:dsql:us-east-1:000000000000:cluster/a";
    let caller = Caller {
        account: "000000000000",
        name: "team",
    };
    let locked = |principal: &str, action: &str| {
        let text = format!(
            r#"{{"Version":"2012-10-17","Statement":{{"Effect":"Deny","Principal":{{"AWS":"{principal}"}},"Action":{action},"Resource":"*","Condition":{{}}}}}}"#
        );
        locks(denials(&text, &caller).expect("a valid policy"), arn)
    };
    for principal in [
        "*",
        "000000000000",
        "arn:aws:iam::000000000000:root",
        "arn:aws:iam::000000000000:role/team",
        "arn:aws:iam::000000000000:user/team",
        "arn:aws:sts::000000000000:assumed-role/team/session",
    ] {
        assert!(locked(principal, r#""dsql:*""#), "{principal}");
        assert!(!locked(principal, r#""dsql:PutClusterPolicy""#));
    }
    for principal in [
        "111111111111",
        "arn:aws:iam::000000000000:role/teams",
        "arn:aws:sts::000000000000:assumed-role/team",
    ] {
        assert!(!locked(principal, r#"["dsql:*"]"#), "{principal}");
    }
}
