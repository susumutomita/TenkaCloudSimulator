//! ec2_native_default_route_store.go. Replace removes and inserts in one
//! transaction, including transitions between native and catalog targets.
use super::{
    BTreeMap, Failure, NATIVE, Network, Result, Snapshot, Transaction, gateway, grant, id, invalid,
    params, projection, read, store, unsupported,
};
use std::net::Ipv4Addr;
mod catalog;
mod input;
pub(in crate::ec2) use catalog::gateway_status;
pub(super) use input::parse;

#[derive(Debug)]
pub(in crate::ec2) struct Request {
    action: String,
    table: String,
    gateway: String,
    destination: String,
    dry: bool,
}
pub(super) fn internal() -> Failure {
    Failure {
        message: "Local native route state could not be changed; nothing was committed.".into(),
        ..Failure::internal()
    }
}

fn prefix(cidr: &str) -> Option<(u32, u8)> {
    let (ip, n) = cidr.split_once('/')?;
    let bits = n.parse::<u8>().ok()?;
    if bits > 32 || bits.to_string() != n {
        return None;
    }
    Some((ip.parse::<Ipv4Addr>().ok()?.into(), bits))
}
fn inside(cidr: &str, block: &str) -> bool {
    let (Some((ip, n)), Some((parent, m))) = (prefix(cidr), prefix(block)) else {
        return false;
    };
    m <= n && (ip ^ parent).leading_zeros() >= u32::from(m)
}

impl Request {
    pub(super) fn apply(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        policy: &Snapshot,
    ) -> Result<String> {
        grant(
            policy,
            region,
            &format!("ec2:{}", self.action),
            "route-table",
            &self.table,
            false,
        )?;
        if self.dry {
            return Err(Failure::invalid(
                "DryRunOperation",
                "The caller has the requested permission; DryRun changed nothing.",
            ));
        }
        if self.action != "CreateRoute" {
            self.change(tx, region, false)?;
        }
        if self.action != "DeleteRoute" {
            self.change(tx, region, true)?;
        }
        Ok("<return>true</return>".into())
    }
    fn change(&self, tx: &Transaction<'_>, region: &str, create: bool) -> Result<()> {
        let table = read(tx, region, &self.table)?;
        let parent = store::load(tx, region, &table.vpc_id)?;
        let mut blocks = vec![parent.cidr];
        let mut added = tx.prepare(
            "SELECT block FROM aws_ec2_cidr_blocks
            WHERE region=? AND vpc=? AND subnet='' ORDER BY seq",
        )?;
        for b in added.query_map([region, &table.vpc_id], |r| r.get::<_, String>(0))? {
            let block = b?;
            let (ip, n, _) = projection::local(&block)?;
            if (ip.is_ipv4() && n > 32) || n > 128 || !block.ends_with(&format!("/{n}")) {
                return Err(internal());
            }
            if ip.is_ipv4() {
                blocks.push(block);
            }
        }
        if !table.cidr.is_empty() && blocks.contains(&self.destination) {
            return Err(invalid(
                "The automatic VPC-local route is not editable in this simulator.",
            ));
        }
        if catalog::change(tx, &table, self, &blocks, create)? {
            return Ok(());
        }
        let (links, mut routes) = gateway::graph(tx, region)?;
        let id = gateway::route_id(&table.id, &self.destination).ok_or_else(internal)?;
        let unclaimed = || -> Result<()> {
            let declared = store::Declarations::new(tx, region)?;
            for name in [&id, &table.id, &table.vpc_id] {
                declared.unclaimed(tx, region, name)?;
            }
            Ok(())
        };
        unclaimed()?;
        let old;
        let gw = if create {
            self.gateway.as_str()
        } else {
            let Some(i) = routes.iter().position(|r| r.id == id) else {
                return Err(Failure::invalid(
                    "InvalidRoute.NotFound",
                    "That IPv4 destination does not exist in this route table.",
                ));
            };
            // The saved target, not a replacement's new target, owns this slot.
            old = routes.remove(i);
            old.gateway_id.as_str()
        };
        let endpoints = gateway::pair(tx, region, gw, &table.vpc_id)?;
        let link = links
            .iter()
            .find(|l| l.gateway_id == gw && l.vpc_id == table.vpc_id)
            .ok_or_else(|| {
                Failure::invalid(
                    "Gateway.NotAttached",
                    "The native internet gateway is not attached to this VPC.",
                )
            })?;
        if create {
            if !gateway::destination_allowed(&self.destination, &endpoints.1.cidr)
                || blocks.iter().skip(1).any(|b| inside(&self.destination, b))
            {
                return Err(invalid(
                    "A non-default route cannot overlap the VPC or the reserved IPv4 service range.",
                ));
            }
            if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
                r.get::<_, i64>(0)
            })? >= 1000
            {
                return Err(Failure::invalid(
                    "RouteLimitExceeded",
                    "The local network resource bound has been reached.",
                ));
            }
            let row = Network::route(
                id.clone(),
                region.into(),
                table.vpc_id.clone(),
                table.id.clone(),
                gw.into(),
                self.destination.clone(),
            );
            store::write(tx, &row, true)?;
            routes.push(row);
            routes.sort_by(|a, b| a.id.cmp(&b.id));
        } else {
            let n=tx.execute("DELETE FROM aws_ec2_network_resources WHERE region=? AND id=? AND stack_id=? AND kind='AWS::EC2::Route' AND revision=1",params![region,id,NATIVE])?;
            if n != 1 || store::read(tx, region, &id)?.is_some() {
                return Err(internal());
            }
        }
        if read(tx, region, &table.id).map_err(|_| internal())? != table
            || gateway::pair(tx, region, gw, &table.vpc_id).map_err(|_| internal())? != endpoints
        {
            return Err(internal());
        }
        let (current, observed) = gateway::graph(tx, region)?;
        unclaimed()?;
        if observed != routes
            || current.iter().find(|l| l.gateway_id == gw) != Some(link)
            || current.iter().find(|l| l.vpc_id == table.vpc_id) != Some(link)
        {
            return Err(internal());
        }
        Ok(())
    }
}
