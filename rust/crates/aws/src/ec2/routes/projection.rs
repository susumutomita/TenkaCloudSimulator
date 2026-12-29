//! Native tables are read from the same verified VPC graph as DescribeVpcs.
//! In particular a missing main table cannot be treated as an empty result.
use super::{Association, BTreeMap, BTreeSet, Result, Route, Table, Transaction, internal, store};
use rusqlite::params;
use std::net::IpAddr;

pub(super) fn local(block: &str) -> Result<(IpAddr, u8, Route)> {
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
            AND kind IN (?3,'AWS::EC2::SubnetRouteTableAssociation','AWS::EC2::Route') AND stack_id<>?4)",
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
    let mut explicit = BTreeMap::<String, Vec<Association>>::new();
    for edge in super::association::inventory(tx, region)? {
        if !seen.insert(edge.id.clone()) {
            return Err(internal());
        }
        explicit
            .entry(edge.route_table_id)
            .or_default()
            .push(Association {
                id: edge.id,
                subnet: edge.subnet_id,
                gateway: String::new(),
                main: false,
            });
    }
    let mut query = tx.prepare(
        "SELECT route_table,id,gateway FROM aws_ec2_edge_associations
               WHERE region=? ORDER BY gateway",
    )?;
    let mut rows = query.query([region])?;
    while let Some(edge) = rows.next()? {
        let id: String = edge.get(1)?;
        seen.insert(id.clone());
        explicit.entry(edge.get(0)?).or_default().push(Association {
            id,
            subnet: String::new(),
            gateway: edge.get(2)?,
            main: false,
        });
    }
    let mut routes = BTreeMap::<String, Vec<Route>>::new();
    for r in super::super::gateway::native_routes(tx, region)? {
        routes.entry(r.route_table_id).or_default().push(Route {
            v4: r.cidr,
            v6: String::new(),
            gateway: r.gateway_id,
            origin: "CreateRoute",
            state: "active",
        });
    }
    let mut query=tx.prepare("SELECT route_table,vpc,destination,gateway FROM aws_ec2_gateway_routes WHERE region=? ORDER BY route_table,destination")?;
    let mut rows = query.query([region])?;
    let mut states = BTreeMap::new();
    while let Some(r) = rows.next()? {
        let gateway: String = r.get(3)?;
        let vpc: String = r.get(1)?;
        let entry = states.entry((gateway.clone(), vpc.clone()));
        let state = match entry {
            std::collections::btree_map::Entry::Occupied(e) => *e.get(),
            std::collections::btree_map::Entry::Vacant(e) => {
                let (_, attached) = super::mutation::gateway_status(tx, region, &gateway, &vpc)?;
                *e.insert(if attached { "active" } else { "blackhole" })
            }
        };
        routes.entry(r.get(0)?).or_default().push(Route {
            v4: r.get(2)?,
            v6: String::new(),
            gateway,
            origin: "CreateRoute",
            state,
        });
    }
    let mut propagating = BTreeMap::<String, Vec<String>>::new();
    let mut query=tx.prepare("SELECT route_table,gateway FROM aws_ec2_route_propagation WHERE region=? ORDER BY route_table,gateway")?;
    let mut rows = query.query([region])?;
    while let Some(r) = rows.next()? {
        propagating.entry(r.get(0)?).or_default().push(r.get(1)?);
    }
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
            let blocks = vpc
                .ipv4
                .iter()
                .chain(&vpc.ipv6)
                .map(|(_, block)| local(block))
                .collect::<Result<Vec<_>>>()?;

            row.routes = blocks.into_iter().map(|(_, _, route)| route).collect();
            if row.id == vpc.main_route_table_id {
                let id = store::main_id("rtbassoc-", region, &row.vpc);
                if !seen.insert(id.clone()) {
                    return Err(internal());
                }
                row.associations.push(Association {
                    id,
                    subnet: String::new(),
                    gateway: String::new(),
                    main: true,
                });
            }
        }
        if let Some(edges) = explicit.remove(&row.id) {
            row.associations.extend(edges);
        }
        if let Some(extra) = routes.remove(&row.id) {
            row.routes.extend(extra);
        }
        row.routes.sort_by_cached_key(|r| {
            let block = if r.v4.is_empty() { &r.v6 } else { &r.v4 };
            let (ip, n) = block.split_once('/')?;
            Some((ip.parse::<IpAddr>().ok()?, n.parse::<u8>().ok()?))
        });
        row.propagating = propagating.remove(&row.id).unwrap_or_default();
        tables.push(row);
    }
    if !explicit.is_empty() || !routes.is_empty() {
        return Err(internal());
    }
    Ok(tables)
}
