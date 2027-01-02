//! Evaluate only the two bundled delegation policies. Every pair must have
//! exactly one owner, and a matching forbid always wins for that owner.
use alloc::{format, string::String};

pub struct Rule(
    pub bool,
    pub &'static str,
    pub &'static str,
    pub &'static str,
);

pub fn owner(rules: &[&Rule], action: &str, resource: &str) -> Result<&'static str, String> {
    let mut owners = ["aws", "tenka"].into_iter().filter(|owner| {
        let mut permitted = false;
        for &&Rule(allow, who, verb, target) in rules {
            if *owner == who && action == verb && (target == "*" || target == resource) {
                if !allow {
                    return false;
                }
                permitted = true;
            }
        }
        permitted
    });
    owners
        .next()
        .filter(|_| owners.next().is_none())
        .ok_or_else(|| format!("expected one owner for {action} {resource}"))
}

#[test]
fn forbid_overrides_permits_and_a_unique_owner_is_required() {
    let cloud = Rule(true, "aws", "serve", "*");
    let local = Rule(true, "tenka", "serve", "s3");
    let deny = Rule(false, "aws", "serve", "s3");
    assert!(owner(&[&cloud, &local], "serve", "s3").is_err());
    assert!(owner(&[&cloud, &deny], "serve", "s3").is_err());
    for rules in [[&deny, &cloud, &local], [&cloud, &local, &deny]] {
        assert_eq!(owner(&rules, "serve", "s3").unwrap(), "tenka");
        assert_eq!(owner(&rules, "serve", "iam").unwrap(), "aws");
        assert!(owner(&rules, "provision", "s3").is_err());
    }
}
