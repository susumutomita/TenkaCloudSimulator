use super::*;

fn complete(value: &str, prefix: &str) -> bool {
    value.strip_prefix(prefix).is_some_and(|suffix| {
        suffix.len() == 17 && suffix.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
    })
}

pub(in crate::ec2::routes::mutation) fn parse(
    action: &str,
    fields: &BTreeMap<String, Vec<String>>,
) -> Result<Request> {
    let delete = action == "DeleteRoute";
    let mut table = "";
    let mut gateway = "";
    let mut destination = "";
    let mut dry = false;
    for (name, values) in fields {
        let [value] = values.as_slice() else {
            return Err(invalid("Each route parameter must be sent once."));
        };
        let v = value.as_str();
        match name.as_str() {
            "Action" | "Version" => {}
            "RouteTableId" => table = v,
            "DestinationCidrBlock" => destination = v,
            "GatewayId" | "TransitGatewayId" | "VpcEndpointId" => {
                if delete {
                    return Err(unsupported(
                        "DeleteRoute uses only the exact destination and route table.",
                    ));
                }
                if v.is_empty() {
                    return Err(Failure::invalid(
                        "MissingParameter",
                        &format!("{name} must name a route target."),
                    ));
                }
                if !gateway.is_empty() {
                    return Err(Failure::invalid(
                        "InvalidParameterCombination",
                        "Send one of GatewayId, TransitGatewayId and VpcEndpointId.",
                    ));
                }
                if complete(v, "tgw-") != (name == "TransitGatewayId") {
                    return Err(invalid(
                        "TransitGatewayId must be a complete tgw- ID, and GatewayId names another gateway.",
                    ));
                }
                if complete(v, "vpce-") != (name == "VpcEndpointId") {
                    return Err(invalid(
                        "VpcEndpointId must be a complete vpce- ID, and GatewayId names a gateway.",
                    ));
                }
                gateway = v;
            }
            "DryRun" => {
                dry = v
                    .parse()
                    .map_err(|_| invalid("DryRun must be true or false."))?
            }
            _ => {
                return Err(unsupported(
                    "Only an IPv4 route to an internet gateway, a virtual private gateway, a transit gateway or a firewall endpoint is supported.",
                ));
            }
        }
    }
    if table.is_empty() || destination.is_empty() || !delete && gateway.is_empty() {
        return Err(Failure::invalid(
            "MissingParameter",
            "RouteTableId and DestinationCidrBlock are required. CreateRoute and ReplaceRoute also require GatewayId, TransitGatewayId or VpcEndpointId.",
        ));
    }
    if !id(table, "rtb-") {
        return Err(Failure::invalid(
            "InvalidRouteTableId.Malformed",
            "RouteTableId must be an rtb- ID.",
        ));
    }
    let (ip, n) =
        prefix(destination).ok_or_else(|| invalid("DestinationCidrBlock must be an IPv4 CIDR."))?;
    let masked = Ipv4Addr::from(ip & u32::MAX.checked_shl(u32::from(32 - n)).unwrap_or_default());
    let cidr = format!("{masked}/{n}");
    if action != "CreateRoute" && cidr != destination {
        return Err(Failure::invalid(
            "InvalidRoute.NotFound",
            "DeleteRoute and ReplaceRoute require the exact saved IPv4 CIDR.",
        ));
    }
    if !delete
        && !id(gateway, "igw-")
        && !["tgw-", "vgw-", "vpce-"]
            .iter()
            .any(|p| complete(gateway, p))
    {
        if gateway.starts_with("vgw-") {
            return Err(Failure::invalid(
                "InvalidVpnGatewayID.Malformed",
                "GatewayId must be a complete vgw- ID.",
            ));
        }
        if !gateway.starts_with("igw-") {
            return Err(unsupported(
                "This target is not an internet gateway or a virtual private gateway.",
            ));
        }
        return Err(Failure::invalid(
            "InvalidInternetGatewayId.Malformed",
            "GatewayId must be an igw- ID.",
        ));
    }
    Ok(Request {
        action: action.into(),
        table: table.into(),
        gateway: gateway.into(),
        destination: cidr,
        dry,
    })
}
