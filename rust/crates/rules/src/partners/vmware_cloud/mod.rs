//! Decisions about the organization, its SDDCs and their hosts. No storage,
//! clock, entropy or wire types.
pub mod network;

use alloc::{collections::BTreeMap, format, string::String, vec::Vec};

pub const MAX_SDDCS: i64 = 10;
pub const MAX_DELETED_SDDCS: i64 = 10;
pub const MAX_CLUSTERS: usize = 20;
pub const MAX_HOSTS: usize = 16;
pub const MAX_TASKS: i64 = 500;

pub const SINGLE_HOST: &str = "1NODE";
pub const SINGLE_AZ: &str = "SingleAZ";
pub const MULTI_AZ: &str = "MultiAZ";

/// The API has more states, such as READY. None of them would be true here.
pub const FAILED: &str = "FAILED";
pub const DELETED: &str = "DELETED";

pub const NOTHING_RUNS: &str = "TenkaCloud Simulator runs no ESXi host, vCenter Server or NSX.";

/// A refusal with the status and the error code of the API.
#[derive(Debug, PartialEq)]
pub struct Fault(pub u16, pub &'static str, pub String);

type Result<T> = core::result::Result<T, Fault>;

pub fn invalid(message: impl Into<String>) -> Fault {
    Fault(400, "INVALID_REQUEST", message.into())
}

pub fn missing(kind: &str, id: &str) -> Fault {
    Fault(404, "NOT_FOUND", format!("There is no {kind} {id}."))
}

pub fn unsupported(message: impl Into<String>) -> Fault {
    Fault(501, "NOT_SUPPORTED", message.into())
}

pub fn limit(message: &str) -> Fault {
    Fault(400, "LIMIT_EXCEEDED", message.into())
}

pub fn forbidden() -> Fault {
    Fault(
        403,
        "FORBIDDEN",
        "The identity is not a member of the organization.".into(),
    )
}

pub fn unauthenticated() -> Fault {
    Fault(
        401,
        "UNAUTHENTICATED",
        "A valid access token of this simulator is required.".into(),
    )
}

/// True for the owner and false for the empty list that anybody else gets.
pub fn access(subject: &str, owner: &str, listing: bool) -> Result<bool> {
    if subject.is_empty() {
        return Err(unauthenticated());
    }
    if owner == subject {
        return Ok(true);
    }
    if listing {
        return Ok(false);
    }
    Err(forbidden())
}

pub fn text(value: &str) -> bool {
    !value.is_empty()
        && value.chars().count() <= 128
        && !value.chars().any(|c| c.is_ascii_control())
}

/// An SDDC that is DELETED takes no change.
pub fn editable(id: &str, state: &str) -> Result<()> {
    if state == DELETED {
        return Err(invalid(format!("The SDDC {id} is DELETED.")));
    }
    Ok(())
}

/// The Region as the API writes it, such as US_WEST_2.
pub fn region(name: &str) -> Option<String> {
    let name = name.to_uppercase().replace('-', "_");
    let parts: Vec<_> = name.split('_').collect();
    let upper = |s: &str| !s.is_empty() && s.bytes().all(|b| b.is_ascii_uppercase());
    let [country, middle @ .., number] = parts.as_slice() else {
        return None;
    };
    (country.len() == 2
        && upper(country)
        && !middle.is_empty()
        && middle.iter().all(|s| upper(s))
        && number.len() == 1
        && number.bytes().all(|b| b.is_ascii_digit()))
    .then_some(name)
}

/// The number of hosts of one cluster.
pub fn host_count(kind: &str, deployment: &str, count: usize) -> Result<()> {
    Err(invalid(match kind == SINGLE_HOST {
        true if count != 1 => "An SDDC of the type 1NODE has one cluster with one host.".into(),
        false if !(2..=MAX_HOSTS).contains(&count) => {
            format!("A cluster has 2 to {MAX_HOSTS} hosts. One host needs the SDDC type 1NODE.")
        }
        _ if deployment == MULTI_AZ && !count.is_multiple_of(2) => {
            "A MultiAZ cluster has the same number of hosts in both Availability Zones.".into()
        }
        _ => return Ok(()),
    }))
}

/// Which hosts stay when some are removed: all but the named ones, or the
/// oldest. `hosts` has the identifier and the zone of each host.
pub fn remaining(
    cluster: &str,
    zones: &[String],
    hosts: &[(&str, &str)],
    count: usize,
    named: &[&str],
) -> Result<Vec<usize>> {
    if !named.is_empty() && named.len() != count || count > hosts.len() {
        return Err(invalid(
            "The member num_hosts must be the number of the hosts to remove.",
        ));
    }
    let size = hosts.len() - count;
    let left: Vec<usize> = (0..hosts.len())
        .filter(|&i| {
            if named.is_empty() {
                i < size
            } else {
                !named.contains(&hosts[i].0)
            }
        })
        .collect();
    if left.len() != size {
        return Err(invalid(format!(
            "The member esxs names a host that the cluster {cluster} does not have, or one twice."
        )));
    }
    let mut each = BTreeMap::new();
    for &i in &left {
        *each.entry(hosts[i].1).or_insert(0) += 1;
    }
    if zones.len() == 2
        && zones
            .iter()
            .any(|zone| each.get(zone.as_str()).copied().unwrap_or(0) * 2 != size)
    {
        return Err(invalid(
            "A MultiAZ cluster has the same number of hosts in both Availability Zones.",
        ));
    }
    Ok(left)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn regions_have_one_spelling() {
        assert_eq!(region("us-west-2").as_deref(), Some("US_WEST_2"));
        assert_eq!(region("US_GOV_EAST_1").as_deref(), Some("US_GOV_EAST_1"));
        for wrong in [
            "",
            "US_2",
            "USA_WEST_2",
            "US__WEST_2",
            "US_WEST_22",
            "us west 2",
        ] {
            assert_eq!(region(wrong), None, "{wrong}");
        }
    }

    #[test]
    fn a_cluster_has_a_valid_number_of_hosts() {
        for (kind, deployment, count, ok) in [
            (SINGLE_HOST, SINGLE_AZ, 1, true),
            (SINGLE_HOST, SINGLE_AZ, 2, false),
            ("", SINGLE_AZ, 1, false),
            ("", SINGLE_AZ, 16, true),
            ("", SINGLE_AZ, 17, false),
            ("", MULTI_AZ, 3, false),
            ("", MULTI_AZ, 4, true),
        ] {
            assert_eq!(
                host_count(kind, deployment, count).is_ok(),
                ok,
                "{kind} {count}"
            );
        }
    }

    #[test]
    fn removing_hosts_keeps_both_zones_equal() {
        let zones = [String::from("a"), String::from("b")];
        let hosts = [("1", "a"), ("2", "b"), ("3", "a"), ("4", "b")];
        assert_eq!(
            remaining("c", &zones, &hosts, 2, &[]),
            Ok(alloc::vec![0, 1])
        );
        assert_eq!(
            remaining("c", &zones, &hosts, 2, &["1", "4"]),
            Ok(alloc::vec![1, 2])
        );
        for (count, named) in [
            (1, &[][..]),
            (2, &["1", "3"][..]),
            (2, &["1", "1"][..]),
            (2, &["1", "5"][..]),
            (2, &["1"][..]),
            (5, &[][..]),
        ] {
            assert!(remaining("c", &zones, &hosts, count, named).is_err());
        }
    }
}
