//! Stack-local dependencies are checked after physical IDs are resolved
//! and before the network row is inserted into the caller's transaction.
use super::*;
fn block(raw: &str) -> Option<(u32, u8)> {
    let (addr, bits) = raw.split_once('/')?;
    let n = bits.parse().ok()?;
    let ip = u32::from(addr.parse::<Ipv4Addr>().ok()?);
    (n <= 32).then_some((ip, n))
}
fn includes(parent: &str, child: &str) -> bool {
    let (Some((a, n)), Some((b, m))) = (block(parent), block(child)) else {
        return false;
    };
    n <= m && (a ^ b).leading_zeros() >= u32::from(n)
}
pub(super) fn connect(tx: &Transaction<'_>, row: &mut Network, existing: &[Network]) -> Result<()> {
    let parent = |id: &str, kind: &str| {
        existing
            .iter()
            .find(|x| x.id == id && x.kind == kind)
            .ok_or_else(internal)
    };
    match row.kind.as_str() {
        security::KIND => security::connect(row, existing)?,
        SUBNET | TABLE => {
            let vpc = parent(&row.vpc_id, KIND)?;
            if row.kind == SUBNET && !includes(&vpc.cidr, &row.cidr) {
                let mut stmt = tx.prepare(
                    "SELECT block FROM aws_ec2_cidr_blocks WHERE region=? AND vpc=? AND subnet=''",
                )?;
                let extra = stmt
                    .query_map([&row.region, &vpc.id], |r| r.get::<_, String>(0))?
                    .collect::<rusqlite::Result<Vec<_>>>()?;
                if !extra.iter().any(|b| includes(b, &row.cidr)) {
                    return Err(internal());
                }
            }
        }
        LINK => {
            parent(&row.vpc_id, KIND)?;
            parent(&row.gateway_id, IGW)?;
        }
        ROUTE => {
            row.vpc_id
                .clone_from(&parent(&row.route_table_id, TABLE)?.vpc_id);
            parent(&row.gateway_id, IGW)?;
            if !existing
                .iter()
                .any(|x| x.kind == LINK && x.gateway_id == row.gateway_id && x.vpc_id == row.vpc_id)
            {
                return Err(internal());
            }
        }
        ASSOC => {
            row.vpc_id
                .clone_from(&parent(&row.subnet_id, SUBNET)?.vpc_id);
            if parent(&row.route_table_id, TABLE)?.vpc_id != row.vpc_id {
                return Err(internal());
            }
        }
        _ => {}
    }
    for other in existing.iter().filter(|x| x.kind == row.kind) {
        let conflict = match row.kind.as_str() {
            LINK => other.vpc_id == row.vpc_id || other.gateway_id == row.gateway_id,
            ASSOC => other.subnet_id == row.subnet_id,
            ROUTE => other.route_table_id == row.route_table_id && other.cidr == row.cidr,
            SUBNET => {
                other.vpc_id == row.vpc_id
                    && (includes(&row.cidr, &other.cidr) || includes(&other.cidr, &row.cidr))
            }
            _ => false,
        };
        if conflict {
            return Err(internal());
        }
    }
    Ok(())
}
