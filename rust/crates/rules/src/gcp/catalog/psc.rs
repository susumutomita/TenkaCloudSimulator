//! Private Service Connect inside one project: which endpoints of a service
//! attachment are connected. Only the decision exists; no packet moves.
use alloc::collections::{BTreeMap, BTreeSet};
use alloc::{vec, vec::Vec};

#[derive(Clone, Copy, Debug)]
pub struct Endpoint<'a> {
    pub status: &'a str,
    /// What the consumer lists may name it by, apart from the project.
    pub network: &'a str,
    pub id: &'a str,
}

#[derive(Debug, Default)]
pub struct Attachment<'a> {
    pub automatic: bool,
    /// Whether a change of the lists also reaches settled connections.
    pub reconcile: bool,
    pub limits: BTreeMap<&'a str, i64>,
    pub rejected: BTreeSet<&'a str>,
}

/// Decide every connection anew, the oldest endpoint first. Without an
/// attachment, which was deleted, all of them close. Running it again changes
/// nothing. Settled connections come first: a lower limit never ends one, and
/// it keeps its place before every waiting endpoint.
pub fn decide<'a>(
    project: &'a str,
    attachment: Option<&Attachment<'a>>,
    endpoints: &[Endpoint<'a>],
) -> Vec<&'a str> {
    let Some(attachment) = attachment else {
        return vec!["CLOSED"; endpoints.len()];
    };
    // The entry of the accept list that counts, and whether the reject list,
    // which wins, names the endpoint.
    let found = |endpoint: &Endpoint<'a>| {
        let names = [project, endpoint.network, endpoint.id];
        let entry = names
            .iter()
            .rev()
            .find_map(|name| attachment.limits.get_key_value(name))
            .map(|(name, limit)| (*name, *limit));
        (entry, names.iter().any(|n| attachment.rejected.contains(n)))
    };
    let mut used: BTreeMap<&str, i64> = BTreeMap::new();
    let mut waiting = Vec::new();
    let mut decided: Vec<&str> = Vec::new();
    for (i, endpoint) in endpoints.iter().enumerate() {
        let (entry, denied) = found(endpoint);
        let status = endpoint.status;
        decided.push(
            if status == "PENDING" || attachment.reconcile && status == "REJECTED" {
                waiting.push(i);
                status
            } else if attachment.reconcile && denied {
                "REJECTED"
            } else if attachment.reconcile && !attachment.automatic && entry.is_none() {
                "PENDING"
            } else {
                if status == "ACCEPTED" {
                    *used.entry(entry.map_or("", |e| e.0)).or_default() += 1;
                }
                status
            },
        );
    }
    for i in waiting {
        let (entry, denied) = found(&endpoints[i]);
        let (name, limit) = entry.unwrap_or_default();
        let used = used.entry(name).or_default();
        decided[i] = if denied {
            "REJECTED"
        } else if attachment.automatic || *used < limit {
            *used += 1;
            "ACCEPTED"
        } else {
            "PENDING"
        };
    }
    decided
}

/// The endpoints that a NAT subnetwork of this size has addresses for.
pub fn addresses(bits: u8) -> i64 {
    (1i64 << (32 - u32::from(bits.min(32)))) - 4
}

#[test]
fn connections_follow_the_lists() {
    let endpoint = |status, network| Endpoint {
        status,
        network,
        id: "id",
    };
    let limits = BTreeMap::from([("n1", 1)]);
    let manual = Attachment {
        limits: limits.clone(),
        ..Attachment::default()
    };
    let waiting = [endpoint("PENDING", "n1"), endpoint("PENDING", "n1")];
    let decide = |a: Option<&Attachment<'static>>, e: &[Endpoint<'static>]| decide("p", a, e);
    assert_eq!(decide(Some(&manual), &waiting), ["ACCEPTED", "PENDING"]);
    // A settled connection keeps its place before an older waiting one.
    let settled = [endpoint("PENDING", "n1"), endpoint("ACCEPTED", "n1")];
    assert_eq!(decide(Some(&manual), &settled), ["PENDING", "ACCEPTED"]);
    let rejecting = Attachment {
        rejected: BTreeSet::from(["n1"]),
        limits,
        ..Attachment::default()
    };
    assert_eq!(decide(Some(&rejecting), &settled), ["REJECTED", "ACCEPTED"]);
    let reconciling = Attachment {
        reconcile: true,
        ..rejecting
    };
    assert_eq!(decide(Some(&reconciling), &settled), ["REJECTED"; 2]);
    let emptied = Attachment {
        reconcile: true,
        ..Attachment::default()
    };
    assert_eq!(decide(Some(&emptied), &settled), ["PENDING"; 2]);
    let automatic = Attachment {
        automatic: true,
        ..Attachment::default()
    };
    assert_eq!(decide(Some(&automatic), &waiting), ["ACCEPTED"; 2]);
    assert_eq!(decide(None, &settled), ["CLOSED"; 2]);
}
