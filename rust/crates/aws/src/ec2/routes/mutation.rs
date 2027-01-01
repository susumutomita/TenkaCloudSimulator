//! Detached native route tables. Match ec2_route_tables_native.go and
//! ec2_route_tables_native_query.go, including authorization on token replay.
use super::{
    BTreeMap, Failure, Result, Table, Transaction, escape, id, invalid, projection, store,
    unsupported,
};
use rusqlite::{OptionalExtension, params};
use store::{Declarations, NATIVE, Network, TABLE, VPC};
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};
mod input;
mod ipv4;
use crate::ec2::gateway;
pub(in crate::ec2) use ipv4::gateway_status;
mod replay;
#[cfg(test)]
mod tests;
pub(in crate::ec2) use input::parse;

#[derive(Debug)]
pub(in crate::ec2) enum Mutation {
    Create(Create),
    Delete(String),
    Route(ipv4::Request),
}
#[derive(Debug, Default)]
pub(in crate::ec2) struct Create {
    vpc: String,
    tags: BTreeMap<String, String>,
    token: String,
}

fn internal() -> Failure {
    Failure {
        message: "Local detached route table metadata could not be changed.".into(),
        ..Failure::internal()
    }
}

fn parent(tx: &Transaction<'_>, region: &str, vpc: &str) -> Result<Network> {
    let v = store::read(tx, region, vpc)?
        .filter(|v| v.kind == VPC)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidVpcID.NotFound",
                "The parent VPC does not exist in this region.",
            )
        })?;
    if v.stack_id != NATIVE {
        return Err(unsupported(
            "Native route tables require an EC2-managed VPC.",
        ));
    }
    store::verify_main(tx, &v, &Declarations::new(tx, region)?)?;
    Ok(v)
}

pub(in crate::ec2) fn read(tx: &Transaction<'_>, region: &str, table: &str) -> Result<Network> {
    let row = store::read(tx, region, table)?
        .filter(|r| r.kind == TABLE)
        .ok_or_else(|| {
            Failure::invalid(
                "InvalidRouteTableID.NotFound",
                "The route table does not exist in this region.",
            )
        })?;
    if row.stack_id != NATIVE {
        return Err(unsupported(
            "This route table is CloudFormation-managed; remove it through its stack.",
        ));
    }
    if row
        .tags
        .as_ref()
        .is_some_and(|m| m.iter().any(|(k, v)| !input::xml(k) || !input::xml(v)))
    {
        return Err(internal());
    }
    let declared = Declarations::new(tx, region)?;
    store::ownership::table(tx, &row, &declared)?;
    let vpc = store::load(tx, region, &row.vpc_id)?;
    store::verify_main(tx, &vpc, &declared)?;
    Ok(row)
}

fn grant(
    policy: &Snapshot,
    region: &str,
    action: &str,
    kind: &str,
    id: &str,
    allocated: bool,
) -> Result<()> {
    let arn = format!("arn:aws:ec2:{region}:000000000000:{kind}/{id}");
    if policy.decision(action, &arn) == Decision::Allowed {
        return Ok(());
    }
    let msg = if allocated {
        "You are not authorized to create this route table.".into()
    } else {
        format!("You are not authorized to perform {action} on {arn}.")
    };
    Err(Failure::denied("UnauthorizedOperation", &msg))
}

impl Mutation {
    pub(in crate::ec2) fn apply(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
    ) -> Result<String> {
        let is_route = matches!(&self, Self::Route(_));
        match self {
            Self::Route(route) => route.apply(tx, region, policy),
            Self::Create(q) => q.create(tx, host, region, policy),
            Self::Delete(id) => delete(tx, region, &id, policy),
        }
        .map_err(|e| {
            if e.status != 500 {
                e
            } else if is_route {
                ipv4::internal()
            } else {
                internal()
            }
        })
    }
}

impl Create {
    fn authorize(&self, region: &str, policy: &Snapshot, id: &str) -> Result<()> {
        grant(
            policy,
            region,
            "ec2:CreateRouteTable",
            "route-table",
            id,
            id != "*",
        )?;
        if !self.tags.is_empty() {
            grant(
                policy,
                region,
                "ec2:CreateTags",
                "route-table",
                id,
                id != "*",
            )?;
        }
        Ok(())
    }
    fn create(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
    ) -> Result<String> {
        grant(
            policy,
            region,
            "ec2:CreateRouteTable",
            "vpc",
            &self.vpc,
            false,
        )?;
        self.authorize(region, policy, "*")?;
        let added = store::catalog::blocks(tx, region)?;
        let receipt = replay::Receipt::new(&self);
        let prior = if let Some(r) = &receipt {
            r.lookup(tx, region, &self, policy)?
        } else {
            None
        };
        let row = if let Some(saved) = prior {
            saved
        } else {
            let id = format!(
                "rtb-{}",
                &tenka_sim_core::id::random_hex::<9>(host).map_err(|_| internal())?[..17]
            );
            self.authorize(region, policy, &id)?;
            let vpc = parent(tx, region, &self.vpc)?;
            if id==store::main_id("rtb-",region,&self.vpc)||tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_ec2_native_route_table_replay WHERE region=? AND route_table_id=?)",[region,&id],|r|r.get::<_,bool>(0))?{
                return Err(internal());
            }
            if tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
                r.get::<_, i64>(0)
            })? >= 1000
            {
                return Err(Failure::invalid(
                    "RouteTableLimitExceeded",
                    "The local network resource bound has been reached.",
                ));
            }
            store::native_rows(tx, region)?;
            let cidr = if vpc.main_route_table_id.is_empty() {
                String::new()
            } else {
                vpc.cidr
            };
            let table = Network::route_table(id, region.into(), self.vpc, cidr, self.tags);
            store::write(tx, &table, true)?;
            let saved = read(tx, region, &table.id)?;
            if saved != table {
                return Err(internal());
            }
            if let Some(r) = receipt {
                r.insert(tx, region, &table.id)?;
            }
            saved
        };
        let mut blocks = Vec::new();
        if !row.cidr.is_empty() {
            blocks.push(projection::local(&row.cidr)?);
        }
        for b in added {
            if b.vpc == row.vpc_id && b.subnet.is_empty() {
                blocks.push(projection::local(&b.block)?);
            }
        }
        blocks.sort_by_key(|(addr, n, _)| (*addr, *n));
        let table = Table {
            id: row.id,
            vpc: row.vpc_id,
            routes: blocks.into_iter().map(|(_, _, route)| route).collect(),
            tags: row.tags.unwrap_or_default(),
            ..Table::default()
        };
        let mut xml = String::new();
        table.xml(&mut xml);
        let inner = xml
            .strip_prefix("<item>")
            .and_then(|s| s.strip_suffix("</item>"))
            .ok_or_else(internal)?;
        let mut out = format!("<routeTable>{inner}</routeTable>");
        if !self.token.is_empty() {
            out.push_str(&format!(
                "<clientToken>{}</clientToken>",
                escape(&self.token)
            ));
        }
        Ok(out)
    }
}

fn delete(tx: &Transaction<'_>, region: &str, id: &str, policy: &Snapshot) -> Result<String> {
    grant(
        policy,
        region,
        "ec2:DeleteRouteTable",
        "route-table",
        id,
        false,
    )?;
    let table = read(tx, region, id)?;
    let dependency = |msg: &str| Failure::invalid("DependencyViolation", msg);
    if table.id == store::main_id("rtb-", region, &table.vpc_id) {
        return Err(dependency(
            "The main route table is removed only with its VPC.",
        ));
    }
    let routes = gateway::native_routes(tx, region)?;
    if routes.iter().any(|r| r.route_table_id == id) {
        return Err(dependency(
            "Delete this route table's saved IPv4 routes first.",
        ));
    }
    let referenced: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_network_resources
        WHERE region=?1 AND id<>?2 AND json_extract(document,'$.RouteTableID')=?2)",
        [region, id],
        |r| r.get(0),
    )?;
    if referenced {
        return Err(dependency(
            "The route table has a network dependency and cannot be removed.",
        ));
    }
    let gateway:Option<String>=tx.query_row("SELECT gateway FROM aws_ec2_edge_associations WHERE region=? AND route_table=? ORDER BY gateway LIMIT 1",[region,id],|r|r.get(0)).optional()?;
    if let Some(gateway) = gateway {
        return Err(dependency(&format!(
            "The route table is associated with {gateway}; disassociate it first."
        )));
    }
    for table in [
        "aws_ec2_gateway_routes",
        "aws_ec2_route_propagation",
        "aws_ec2_edge_associations",
    ] {
        tx.execute(
            &format!("DELETE FROM {table} WHERE region=? AND route_table=?"),
            [region, id],
        )?;
    }
    let removed=tx.execute("DELETE FROM aws_ec2_network_resources WHERE region=? AND id=? AND stack_id=? AND kind=? AND revision=?",params![region,id,NATIVE,TABLE,table.revision])?;
    if removed != 1 || store::read(tx, region, id)?.is_some() {
        return Err(internal());
    }
    if gateway::native_routes(tx, region)? != routes {
        return Err(internal());
    }
    Ok("<return>true</return>".into())
}
