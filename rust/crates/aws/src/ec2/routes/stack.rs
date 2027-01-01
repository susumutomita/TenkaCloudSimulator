//! Stack-owned route tables have only their explicit routes and associations.
//! See describeEC2RouteTablesInSnapshot and projectEC2RouteTables.
use super::{Association, BTreeMap, Result, Route, Table, Transaction, internal, store};
use crate::ec2::gateway::cloudformation::route_rows;
use rusqlite::params;

#[cfg(test)]
mod tests;

const ROUTE: &str = "AWS::EC2::Route";
const ASSOCIATION: &str = "AWS::EC2::SubnetRouteTableAssociation";

// A surviving claim or resource is sufficient to select a stack. A stack
// with no route-table witnesses is independent of this read.
fn owners(tx: &Transaction<'_>, region: &str) -> Result<Vec<String>> {
    let mut stmt = tx.prepare(
        "SELECT stack_id FROM aws_cfn_ownership WHERE namespace=?1 AND kind IN (?2,?3,?4)
         UNION SELECT stack_id FROM aws_ec2_network_resources
             WHERE region=?5 AND kind IN (?2,?3,?4) AND stack_id<>?6
         ORDER BY 1 LIMIT 1001",
    )?;
    let owners = stmt
        .query_map(
            [
                format!("ec2-network:{region}").as_str(),
                store::TABLE,
                ROUTE,
                ASSOCIATION,
                region,
                store::NATIVE,
            ],
            |r| r.get::<_, String>(0),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if owners.len() > 1000 {
        return Err(internal());
    }
    Ok(owners)
}

fn project(rows: Vec<store::Network>, tables: &mut Vec<Table>) -> Result<()> {
    let mut indexes = BTreeMap::new();
    for row in rows.iter().filter(|r| r.kind == store::TABLE) {
        indexes.insert(row.id.clone(), tables.len());
        tables.push(Table {
            id: row.id.clone(),
            vpc: row.vpc_id.clone(),
            tags: row.tags.clone().unwrap_or_default(),
            ..Table::default()
        });
    }
    // Resource rows arrive in physical ID order. A disabled route was
    // validated with its peers but is not advertised by DescribeRouteTables.
    for row in rows {
        if !(row.kind == ASSOCIATION || row.kind == ROUTE && row.route_enabled) {
            continue;
        }
        let index = *indexes.get(&row.route_table_id).ok_or_else(internal)?;
        let table = &mut tables[index];
        if row.kind == ASSOCIATION {
            table.associations.push(Association {
                id: row.id,
                subnet: row.subnet_id,
                gateway: String::new(),
                main: false,
            });
        } else {
            table.routes.push(Route {
                v4: row.cidr,
                v6: String::new(),
                gateway: row.gateway_id,
                origin: "CreateRoute",
                state: "active",
            });
        }
    }
    Ok(())
}

pub(super) fn append(tx: &Transaction<'_>, region: &str, tables: &mut Vec<Table>) -> Result<()> {
    let owners = owners(tx, region)?;
    // The typed decoder alone cannot distinguish a missing flag from false.
    let malformed: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_network_resources AS route
         WHERE region=? AND kind=? AND
            (COALESCE(json_type(route.document,'$.RouteEnabled'),'') NOT IN ('true','false')
             OR (SELECT count(*) FROM json_each(route.document)
                 WHERE lower(key)='routeenabled')<>1))",
        [region, ROUTE],
        |r| r.get(0),
    )?;
    if malformed {
        return Err(internal());
    }
    // Count native tables, explicit subnet links and IPv4 routes, plus
    // every network resource of each selected stack. Catalog edges and
    // synthesized local routes do not contribute to this bound.
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_ec2_network_resources
         WHERE region=? AND stack_id=? AND kind IN (?,?,?)",
        params![region, store::NATIVE, store::TABLE, ROUTE, ASSOCIATION],
        |r| r.get(0),
    )?;
    let mut count = usize::try_from(count).map_err(|_| internal())?;
    if count > 1000 {
        return Err(internal());
    }
    for owner in owners {
        let rows = route_rows(tx, region, &owner).map_err(|_| internal())?;
        count += rows.len();
        if count > 1000 {
            return Err(internal());
        }
        project(rows, tables)?;
    }
    tables.sort_by(|a, b| a.id.cmp(&b.id));
    Ok(())
}
