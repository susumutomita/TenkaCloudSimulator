//! Persist bounded WAF counters per ACL generation, rule, address and slot.
use super::{Error, Result, internal, store};
use rusqlite::{Transaction, params};
use serde::Serialize;
use std::{collections::BTreeMap, net::IpAddr};
use tenka_sim_core::Host;
#[cfg(any(
    test,
    all(
        feature = "python",
        any(not(target_family = "wasm"), feature = "browser-stack")
    )
))]
use tenka_sim_rules::waf::{MAX_WINDOW, RateBased};
use tenka_sim_rules::waf::{RATE_ADDRESSES, RATE_SLOT, WebAcl};

fn slot(host: &dyn Host) -> i64 {
    host.unix_millis().div_euclid(1000) / RATE_SLOT
}

/// Return the completed slots, excluding the request just counted. A stale
/// generation must neither increment nor see the current generation's counts.
#[cfg(any(
    test,
    all(
        feature = "python",
        any(not(target_family = "wasm"), feature = "browser-stack")
    )
))]
#[expect(
    clippy::too_many_arguments,
    reason = "identity, generation and request key correspond to the WAF rate statement"
)]
pub(crate) fn count(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    acl_id: &str,
    token: &str,
    rule: &str,
    address: &str,
    rate: &RateBased,
) -> Result<i64> {
    use rusqlite::OptionalExtension;
    let present = slot(host);
    let insert = "INSERT INTO aws_wafv2_rates(region,acl_id,rule,address,slot,requests)
         SELECT region,id,?4,?5,?6,1 FROM aws_wafv2_acls WHERE region=?1 AND id=?2 AND lock_token=?3
           AND (EXISTS(SELECT 1 FROM aws_wafv2_rates WHERE region=?1 AND acl_id=?2 AND rule=?4 AND address=?5 AND slot=?6)
            OR (SELECT count(*) FROM aws_wafv2_rates WHERE slot=?6 AND region=?1 AND acl_id=?2 AND rule=?4)<?7)
         ON CONFLICT(region,acl_id,rule,address,slot) DO UPDATE SET requests=requests+1 RETURNING requests";
    let requests: Option<i64> = tx
        .query_row(
            insert,
            params![
                region,
                acl_id,
                token,
                rule,
                address,
                present,
                RATE_ADDRESSES
            ],
            |r| r.get(0),
        )
        .optional()?;
    if requests == Some(1) {
        tx.execute(
            "DELETE FROM aws_wafv2_rates WHERE slot<?",
            [present - MAX_WINDOW / RATE_SLOT],
        )?;
    }
    let (first, last) = rate.slots(present);
    Ok(tx.query_row(
        "SELECT COALESCE(sum(requests),0) FROM aws_wafv2_rates
        WHERE region=?1 AND acl_id=?2 AND rule=?4 AND address=?5 AND slot BETWEEN ?6 AND ?7
        AND EXISTS(SELECT 1 FROM aws_wafv2_acls WHERE region=?1 AND id=?2 AND lock_token=?3)",
        params![region, acl_id, token, rule, address, first, last],
        |r| r.get(0),
    )?)
}

pub(super) fn reset(tx: &Transaction<'_>, region: &str, old: &WebAcl, next: &WebAcl) -> Result<()> {
    for rule in &old.rules {
        if rule.statement.rate_based_statement.is_some()
            && !next
                .rules
                .iter()
                .any(|r| r.name == rule.name && r.statement == rule.statement)
        {
            tx.execute(
                "DELETE FROM aws_wafv2_rates WHERE region=? AND acl_id=? AND rule=?",
                [region, &old.id, &rule.name],
            )?;
        }
    }
    Ok(())
}

#[derive(Debug, Serialize)]
pub(crate) struct ManagedKeys {
    #[serde(rename = "IPAddressVersion")]
    pub ip_address_version: &'static str,
    #[serde(rename = "Addresses")]
    pub addresses: Vec<String>,
}

pub(crate) fn managed_keys(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    id: &str,
    name: &str,
    rule: &str,
) -> Result<BTreeMap<&'static str, ManagedKeys>> {
    let (acl, _) = store::get(tx, region, id, name)?;
    let rate = acl
        .rules
        .iter()
        .find(|r| r.name == rule)
        .and_then(|r| r.statement.rate_based_statement.as_ref())
        .ok_or_else(|| {
            Error(
                "WAFNonexistentItemException",
                "The Web ACL has no rate-based rule with this name.".into(),
            )
        })?;
    if rate.aggregate_key_type != "IP" {
        return Err(Error(
            "WAFUnsupportedAggregateKeyTypeException",
            "Only a rule that aggregates on the IP address has managed keys.".into(),
        ));
    }
    let (first, last) = rate.slots(slot(host));
    let mut query = tx.prepare(
        "SELECT address FROM aws_wafv2_rates
        WHERE region=? AND acl_id=? AND rule=? AND slot BETWEEN ? AND ?
        GROUP BY address HAVING sum(requests)>? ORDER BY sum(requests) DESC,address LIMIT ?",
    )?;
    let mut rows = query.query(params![
        region,
        id,
        rule,
        first,
        last,
        rate.limit,
        RATE_ADDRESSES
    ])?;
    let mut v4 = ManagedKeys {
        ip_address_version: "IPV4",
        addresses: Vec::new(),
    };
    let mut v6 = ManagedKeys {
        ip_address_version: "IPV6",
        addresses: Vec::new(),
    };
    while let Some(row) = rows.next()? {
        let value: String = row.get(0)?;
        match value.parse::<IpAddr>().map_err(|_| internal())? {
            IpAddr::V4(ip) => v4.addresses.push(format!("{ip}/32")),
            IpAddr::V6(ip) => v6.addresses.push(format!("{ip}/128")),
        }
    }
    Ok(BTreeMap::from([
        ("ManagedKeysIPV4", v4),
        ("ManagedKeysIPV6", v6),
    ]))
}
