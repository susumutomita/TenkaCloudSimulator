//! Native tables are read from the same verified VPC graph as DescribeVpcs.
//! In particular a missing main table cannot be treated as an empty result.
use super::{Association, BTreeMap, BTreeSet, Result, Route, Table, Transaction, internal, store};
use rusqlite::params;
use std::net::IpAddr;

fn local(block: &str) -> Result<(IpAddr, u8, Route)> {
    let (ip, n) = block.split_once('/').ok_or_else(internal)?;
    let ip: IpAddr = ip.parse().map_err(|_| internal())?;
    let n = n.parse::<u8>().map_err(|_| internal())?;
    let (v4, v6) = if ip.is_ipv4() {
        (block.to_owned(), String::new())
    } else {
        (String::new(), block.to_owned())
    };
    Ok((
        ip,
        n,
        Route {
            v4,
            v6,
            gateway: "local".into(),
            origin: "CreateRouteTable",
            state: "active",
        },
    ))
}

pub(super) fn tables(tx: &Transaction<'_>, region: &str) -> Result<Vec<Table>> {
    // Never report a partial graph when the database contains edges or
    // CloudFormation tables not yet supported by this projection.
    let unsupported:bool=tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=?2
            AND kind IN ('AWS::EC2::RouteTable','AWS::EC2::Route','AWS::EC2::SubnetRouteTableAssociation'))
          OR EXISTS(SELECT 1 FROM aws_ec2_network_resources WHERE region=?1
            AND ((kind=?3 AND stack_id<>?4) OR kind IN ('AWS::EC2::Route','AWS::EC2::SubnetRouteTableAssociation')))
          OR EXISTS(SELECT 1 FROM aws_ec2_gateway_routes WHERE region=?1)
          OR EXISTS(SELECT 1 FROM aws_ec2_edge_associations WHERE region=?1)
          OR EXISTS(SELECT 1 FROM aws_ec2_route_propagation WHERE region=?1)",
        params![region,format!("ec2-network:{region}"),store::TABLE,store::NATIVE],|r|r.get(0))?;
    if unsupported {
        return Err(internal());
    }
    let vpcs = store::describe(tx, region)?;
    let by_id: BTreeMap<_, _> = vpcs
        .iter()
        .filter(|v| v.stack_id == store::NATIVE)
        .map(|v| (v.id.as_str(), v))
        .collect();
    let mut seen = BTreeSet::new();
    let mut tables = Vec::new();
    for t in store::native_rows(tx, region)?
        .into_iter()
        .filter(|r| r.kind == store::TABLE)
    {
        let vpc = by_id.get(t.vpc_id.as_str()).ok_or_else(internal)?;
        let tags = t.tags.unwrap_or_default();
        if tags.iter().any(|(k,v)|k.chars().chain(v.chars()).any(|c|matches!(c,'\0'..='\u{8}'|'\u{b}'|'\u{c}'|'\u{e}'..='\u{1f}'|'\u{fffe}'|'\u{ffff}'))){
            return Err(internal());
        }
        let mut row = Table {
            id: t.id,
            vpc: t.vpc_id,
            tags,
            ..Table::default()
        };
        if !t.cidr.is_empty() {
            let mut blocks = vpc
                .ipv4
                .iter()
                .chain(&vpc.ipv6)
                .map(|(_, block)| local(block))
                .collect::<Result<Vec<_>>>()?;
            blocks.sort_by_key(|(ip, n, _)| (*ip, *n));
            row.routes = blocks.into_iter().map(|(_, _, route)| route).collect();
            if row.id == vpc.main_route_table_id {
                let id = store::main_id("rtbassoc-", region, &row.vpc);
                if !seen.insert(id.clone()) {
                    return Err(internal());
                }
                row.associations.push(Association {
                    id,
                    subnet: String::new(),
                    main: true,
                });
            }
        }
        tables.push(row);
    }
    Ok(tables)
}
