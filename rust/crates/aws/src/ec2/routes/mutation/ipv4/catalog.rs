//! Local catalog targets (ec2_gateway_routes.go, catalog/ec2_routes.go).
//! Attachment checks and native route limits share the caller's transaction.
use super::*;
use rusqlite::OptionalExtension;

pub(in crate::ec2) fn gateway_status(
    tx: &Transaction<'_>,
    region: &str,
    gateway: &str,
    vpc: &str,
) -> Result<(bool, bool)> {
    if gateway.starts_with("tgw-") {
        let attached = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources
            WHERE region=? AND service='ec2' AND kind='transitGatewayAttachment'
            AND json_extract(document,'$.TransitGatewayId')=?
            AND json_extract(document,'$.VpcId')=?)",
            [region, gateway, vpc],
            |r| r.get::<_, bool>(0),
        )?;
        return Ok((attached, attached));
    }
    let found: Option<bool> = if gateway.starts_with("vpce-") {
        // A firewall endpoint requires a surviving mapping to a subnet
        // in the firewall VPC, with a nonempty availability zone.
        tx.query_row(
            "SELECT json_extract(f.document,'$.VpcId')=?3
            FROM aws_catalog_resources AS f,
                json_each(f.document,'$.EndpointIds') AS e,
                json_each(f.document,'$.SubnetMappings') AS m
            JOIN aws_ec2_network_resources AS s ON s.id=e.key AND s.region=f.region
            WHERE f.region=?1 AND f.service='network-firewall' AND f.kind='firewall'
              AND e.value=?2 AND json_extract(m.value,'$.SubnetId')=e.key
              AND s.kind='AWS::EC2::Subnet'
              AND json_extract(s.document,'$.VPCID')=json_extract(f.document,'$.VpcId')
              AND json_extract(s.document,'$.AvailabilityZone')<>''
            ORDER BY f.seq LIMIT 1",
            [region, gateway, vpc],
            |r| r.get(0),
        )
        .optional()?
    } else {
        tx.query_row(
            "SELECT COALESCE(json_extract(document,'$.VpcAttachments[0].VpcId'),'')=?3
            FROM aws_catalog_resources WHERE region=?1 AND service='ec2'
              AND kind='vpnGateway' AND id=?2 ORDER BY seq LIMIT 1",
            [region, gateway, vpc],
            |r| r.get(0),
        )
        .optional()?
    };
    Ok((found.is_some(), found.unwrap_or(false)))
}

pub(super) fn change(
    tx: &Transaction<'_>,
    table: &Network,
    q: &Request,
    blocks: &[String],
    create: bool,
) -> Result<bool> {
    let region = table.region.as_str();
    let gateway = q.gateway.as_str();
    let destination = q.destination.as_str();
    let id = table.id.as_str();
    let args = [region, id, destination];
    if !create {
        let found = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ec2_gateway_routes
            WHERE region=? AND route_table=? AND destination=?)",
            args,
            |r| r.get::<_, bool>(0),
        )?;
        if found
            && tx.execute(
                "DELETE FROM aws_ec2_gateway_routes
            WHERE region=? AND route_table=? AND destination=?",
                args,
            )? != 1
        {
            return Err(internal());
        }
        return Ok(found);
    }
    let (total, in_table, exists): (i64, i64, bool) = tx.query_row(
        "SELECT count(*),count(CASE WHEN route_table=?2 THEN 1 END),
        count(CASE WHEN route_table=?2 AND destination=?3 THEN 1 END)>0
        FROM aws_ec2_gateway_routes WHERE region=?1",
        args,
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
    )?;
    let routes = gateway::native_routes(tx, region)?;
    let native = routes.iter().filter(|r| r.route_table_id == id);
    if exists || native.clone().any(|r| r.cidr == destination) {
        return Err(Failure::invalid(
            "RouteAlreadyExists",
            "This IPv4 destination already exists in this route table.",
        ));
    }
    if total >= 1000 || in_table + native.count() as i64 >= 16 {
        return Err(Failure::invalid(
            "RouteLimitExceeded",
            "The local IPv4 route-table bound has been reached.",
        ));
    }
    let edge: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_edge_associations WHERE region=? AND route_table=?)",
        [region, id],
        |r| r.get(0),
    )?;
    if !edge && gateway.starts_with("igw-") {
        return Ok(false);
    }
    let firewall = gateway.starts_with("vpce-");
    if edge && (!firewall || !blocks.iter().any(|b| inside(destination, b))) {
        return Err(invalid(
            "The route table is associated with an internet gateway, so it takes only routes from subnets of the VPC to firewall endpoints.",
        ));
    }
    let subnet = firewall
        && store::native_rows(tx, region)?.iter().any(|r| {
            r.kind == "AWS::EC2::Subnet" && r.vpc_id == table.vpc_id && r.cidr == destination
        });
    if !subnet {
        for block in blocks
            .iter()
            .map(String::as_str)
            .chain(["169.254.168.0/22"])
        {
            if inside(destination, block) {
                return Err(invalid(&format!(
                    "The destination is inside {block}, which keeps its own route."
                )));
            }
        }
    }
    let (found, attached) = gateway_status(tx, region, gateway, &table.vpc_id)?;
    if !found {
        if gateway.starts_with("tgw-") {
            return Err(Failure::invalid(
                "InvalidTransitGatewayID.NotFound",
                &format!(
                    "The transit gateway '{gateway}' does not exist, or has no attachment to the VPC of the route table."
                ),
            ));
        }
        if firewall {
            return Err(Failure::invalid(
                "InvalidVpcEndpointId.NotFound",
                &format!(
                    "The firewall endpoint '{gateway}' does not exist. A route can name only the endpoints that DescribeFirewall of AWS Network Firewall returns."
                ),
            ));
        }
        return Err(Failure::invalid(
            "InvalidGatewayID.NotFound",
            &format!("The gateway ID '{gateway}' does not exist."),
        ));
    }
    if !attached {
        return Err(invalid(&format!(
            "The route table {id} and the gateway {gateway} belong to different networks."
        )));
    }
    if tx.execute("INSERT INTO aws_ec2_gateway_routes(region,route_table,destination,vpc,gateway) VALUES(?,?,?,?,?)",params![region,id,destination,table.vpc_id,gateway])?!=1{
        return Err(internal());
    }
    Ok(true)
}
