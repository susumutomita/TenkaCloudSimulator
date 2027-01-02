//! Explicit subnet bindings. Authorization of the old pair and the change
//! must use the same SQLite snapshot, including for replacement dry runs.
use super::{Failure, Result, Transaction, id, invalid, mutation, store, unsupported};
use crate::ec2::store::{NATIVE, Network};
use rusqlite::{OptionalExtension, params};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};
mod edge;
mod persistence;
#[cfg(test)]
mod tests;
pub(super) use persistence::inventory;
pub(in crate::ec2) use persistence::validate;

const KIND: &str = "AWS::EC2::SubnetRouteTableAssociation";
const ADD: &str = "AssociateRouteTable";
const DROP: &str = "DisassociateRouteTable";
const REPLACE: &str = "ReplaceRouteTableAssociation";
const SUCCESS: &str = "<return>true</return>";

#[derive(Debug, Default)]
pub(in crate::ec2) struct Mutation {
    action: String,
    table: String,
    subnet: String,
    gateway: String,
    association: String,
    dry: bool,
}

pub(in crate::ec2) fn parse(
    action: &str,
    fields: &BTreeMap<String, Vec<String>>,
) -> Result<Mutation> {
    let mut q = Mutation {
        action: action.to_owned(),
        ..Mutation::default()
    };
    for (key, values) in fields {
        let [v] = values.as_slice() else {
            return Err(invalid("Each association parameter must be sent once."));
        };
        match (action, key.as_str()) {
            (_, "Action" | "Version") => {}
            (_, "DryRun") if v == "false" => {}
            (REPLACE, "DryRun") => {
                q.dry = v
                    .parse()
                    .map_err(|_| invalid("DryRun must be true or false."))?
            }
            (ADD | REPLACE, "RouteTableId") => q.table.clone_from(v),
            (ADD, "SubnetId") => q.subnet.clone_from(v),
            (ADD, "GatewayId") => q.gateway.clone_from(v),
            (DROP | REPLACE, "AssociationId") => q.association.clone_from(v),
            _ => {
                return Err(unsupported(
                    "Unsupported parameter for this route table association.",
                ));
            }
        }
    }
    let missing = |msg| Failure::invalid("MissingParameter", msg);
    let table = || {
        Failure::invalid(
            "InvalidRouteTableID.Malformed",
            "RouteTableId must be an rtb- ID.",
        )
    };
    match action {
        ADD => {
            if q.table.is_empty() || (q.subnet.is_empty() && q.gateway.is_empty()) {
                return Err(missing(
                    "RouteTableId and SubnetId or GatewayId are required.",
                ));
            }
            if !id(&q.table, "rtb-") {
                return Err(table());
            }
            if !q.gateway.is_empty() {
                if !q.subnet.is_empty() {
                    return Err(Failure::invalid(
                        "InvalidParameterCombination",
                        "Send either SubnetId or GatewayId.",
                    ));
                }
                if !id(&q.gateway, "igw-") {
                    return Err(unsupported(
                        "Only an internet gateway is supported as the GatewayId of a route table association.",
                    ));
                }
            } else if !id(&q.subnet, "subnet-") {
                return Err(invalid(
                    "Only one explicit SubnetId is accepted as an association target.",
                ));
            }
        }
        DROP => {
            if q.association.is_empty() {
                return Err(missing("AssociationId is required."));
            }
            if !id(&q.association, "rtbassoc-") {
                return Err(invalid("AssociationId must be an rtbassoc- ID."));
            }
        }
        REPLACE => {
            if q.association.is_empty() || q.table.is_empty() {
                return Err(missing("AssociationId and RouteTableId are required."));
            }
            if !id(&q.association, "rtbassoc-") {
                return Err(invalid(
                    "Replace requires one existing native subnet association ID.",
                ));
            }
            if !id(&q.table, "rtb-") {
                return Err(table());
            }
        }
        _ => {
            return Err(unsupported(
                "Unsupported native route table association operation.",
            ));
        }
    }
    Ok(q)
}
fn denied() -> Failure {
    Failure::denied(
        "UnauthorizedOperation",
        "The selected identity cannot change this route table association.",
    )
}
fn associated(tag: &str, id: &str) -> String {
    format!(
        "<{tag}>{}</{tag}><associationState><state>associated</state></associationState>",
        super::escape(id)
    )
}
impl Mutation {
    pub(in crate::ec2) fn apply(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
        admin: bool,
    ) -> Result<String> {
        self.execute(tx, host, region, policy, admin)
            .map_err(|mut e| {
                if e.status == 500 {
                    e.message =
                        "Local explicit route table association could not be changed.".into();
                }
                e
            })
    }
    fn execute(
        &self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
        admin: bool,
    ) -> Result<String> {
        let action = format!("ec2:{}", self.action);
        let check = |kind: &str, name: &str| {
            let target = format!("arn:aws:ec2:{region}:000000000000:{kind}/{name}");
            if policy.decision(&action, &target) == Decision::Allowed {
                Ok(())
            } else {
                Err(denied())
            }
        };
        if self.action != DROP {
            check("route-table", &self.table)?;
        }
        if self.action == ADD {
            if !self.gateway.is_empty() {
                check("internet-gateway", &self.gateway)?;
                let new = edge::associate(tx, host, region, &self.table, &self.gateway)?;
                return Ok(associated("associationId", &new));
            }
            check("subnet", &self.subnet)?;
            let new = persistence::associate(tx, host, region, &self.table, &self.subnet)?;
            return Ok(associated("associationId", &new));
        }
        let edge: Option<(String, String)> = tx
            .query_row(
                "SELECT route_table,gateway FROM aws_ec2_edge_associations
            WHERE region=? AND id=? ORDER BY gateway LIMIT 1",
                [region, &self.association],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .optional()?;
        if let Some((table, gateway)) = edge {
            check("route-table", &table)?;
            check("internet-gateway", &gateway)?;
            if self.action == REPLACE {
                return Err(unsupported(
                    "The association of an internet gateway is not replaced; disassociate it and associate the other route table.",
                ));
            }
            if tx.execute(
                "DELETE FROM aws_ec2_edge_associations WHERE region=? AND gateway=? AND id=?",
                params![region, gateway, self.association],
            )? != 1
            {
                return Err(Failure::internal());
            }
            return Ok(SUCCESS.into());
        }
        let old = store::read(tx, region, &self.association)
            .map_err(|e| if admin { e } else { denied() })?
            .filter(|v| v.kind == KIND && v.stack_id == NATIVE)
            .ok_or_else(|| {
                if admin {
                    Failure::invalid(
                        "InvalidAssociationID.NotFound",
                        "No native route table association with this ID exists in this region.",
                    )
                } else {
                    denied()
                }
            })?;
        if !id(&old.route_table_id, "rtb-") || !id(&old.subnet_id, "subnet-") {
            return Err(denied());
        }
        check("route-table", &old.route_table_id)?;
        check("subnet", &old.subnet_id)?;
        if self.dry {
            return Err(Failure::invalid(
                "DryRunOperation",
                "The required permissions are present; the request was not executed.",
            ));
        }
        if self.action == DROP {
            inventory(tx, region)?;
            persistence::remove(tx, &old)?;
            return Ok(SUCCESS.into());
        }
        let new = persistence::replace(tx, host, &old, &self.table)?;
        Ok(associated("newAssociationId", &new))
    }
}
