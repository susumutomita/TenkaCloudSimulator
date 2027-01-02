//! Regional DescribeRouteTables. Validate the complete projection before
//! applying an exact ID, subnet selector, or continuation (ec2_route_tables_read.go).
use super::{Failure, Result, store, xml::escape};
use rusqlite::Transaction;
use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write;

pub(super) mod association;
pub(super) mod mutation;
mod page;
mod projection;
mod stack;
#[cfg(test)]
mod tests;

const OWNER: &str = "000000000000";

#[derive(Debug, Default)]
pub(super) struct Query {
    exact: Option<String>,
    subnets: Vec<String>,
    size: Option<usize>,
    token: Option<String>,
}

fn internal() -> Failure {
    Failure {
        message: "Local route-table ownership or state is inconsistent or exceeds the local bound."
            .into(),
        ..Failure::internal()
    }
}
fn invalid(msg: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", msg)
}
fn unsupported(msg: &str) -> Failure {
    Failure::invalid("UnsupportedOperation", msg)
}
fn token_error() -> Failure {
    Failure::invalid(
        "InvalidNextToken",
        "The route table page token is invalid or no longer current; start a new list.",
    )
}
fn id(s: &str, prefix: &str) -> bool {
    s.strip_prefix(prefix).is_some_and(|digits| {
        matches!(digits.len(), 8 | 17)
            && digits.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
    })
}

fn once(v: &[String]) -> Result<&str> {
    let [one] = v else {
        return Err(invalid("DescribeRouteTables parameters must be sent once."));
    };
    Ok(one)
}
pub(super) fn parse(fields: &BTreeMap<String, Vec<String>>) -> Result<Query> {
    let mut q = Query::default();
    if let Some(ids) = fields.get("RouteTableId.1") {
        if ids.len() != 1 || !id(&ids[0], "rtb-") {
            return Err(Failure::invalid(
                "InvalidRouteTableId.Malformed",
                "RouteTableId.1 must be exactly one rtb- ID.",
            ));
        }
        if fields.contains_key("MaxResults") || fields.contains_key("NextToken") {
            return Err(Failure::invalid(
                "InvalidParameterCombination",
                "RouteTableId.1 cannot be combined with pagination.",
            ));
        }
        for (name, values) in fields {
            if !matches!(name.as_str(), "Action" | "Version" | "RouteTableId.1") {
                return Err(unsupported(
                    "The single exact route-table selector cannot be combined with other options.",
                ));
            }
            once(values)?;
        }
        q.exact = Some(ids[0].clone());
        return Ok(q);
    }
    if let Some(values) = fields.get("MaxResults") {
        let value = once(values)?;
        let size = value
            .parse::<usize>()
            .ok()
            .filter(|v| (5..=100).contains(v) && v.to_string() == value)
            .ok_or_else(|| {
                Failure::invalid(
                    "InvalidMaxResults",
                    "MaxResults must be an integer from 5 to 100.",
                )
            })?;
        q.size = Some(size);
    }
    if let Some(values) = fields.get("NextToken") {
        let token = once(values)?;
        if token.len() != 48 {
            return Err(token_error());
        }
        q.token = Some(token.to_owned());
    }
    let mut named = false;
    let mut indexed = BTreeMap::new();
    for (key, values) in fields {
        let value = once(values)?;
        match key.as_str() {
            "Action" | "Version" | "MaxResults" | "NextToken" => {}
            "Filter.1.Name" => {
                if value != "association.subnet-id" {
                    return Err(unsupported(
                        "DescribeRouteTables supports only the association.subnet-id filter.",
                    ));
                }
                named = true;
            }
            _ => {
                let n = key.strip_prefix("Filter.1.Value.").ok_or_else(|| {
                    unsupported("That DescribeRouteTables option is not supported.")
                })?;
                if !matches!(n.as_bytes(), [b'1'..=b'8']) {
                    return Err(invalid("Use 1–8 continuous association.subnet-id values."));
                }
                if !id(value, "subnet-") {
                    return Err(Failure::invalid(
                        "InvalidSubnetID.Malformed",
                        "association.subnet-id values must be exact subnet IDs.",
                    ));
                }
                indexed.insert(usize::from(n.as_bytes()[0] - b'0'), value.to_owned());
            }
        }
    }
    if named == indexed.is_empty() || indexed.keys().copied().ne(1..=indexed.len()) {
        return Err(invalid(
            "association.subnet-id requires a name and 1–8 continuous values.",
        ));
    }
    q.subnets = indexed.into_values().collect();
    q.subnets.sort();
    q.subnets.dedup();
    Ok(q)
}

#[derive(Default)]
struct Table {
    id: String,
    vpc: String,
    propagating: Vec<String>,
    routes: Vec<Route>,
    associations: Vec<Association>,
    tags: BTreeMap<String, String>,
}
struct Route {
    v4: String,
    v6: String,
    gateway: String,
    origin: &'static str,
    state: &'static str,
}
impl Route {
    fn transit(&self) -> bool {
        self.gateway.len() == 21 && id(&self.gateway, "tgw-")
    }
}
struct Association {
    gateway: String,
    id: String,
    subnet: String,
    main: bool,
}
impl Table {
    fn xml(&self, out: &mut String) {
        let _ = write!(
            out,
            "<item><routeTableId>{}</routeTableId><vpcId>{}</vpcId><ownerId>{OWNER}</ownerId><routeSet>",
            self.id, self.vpc
        );
        for route in &self.routes {
            let (name, destination) = if route.v4.is_empty() {
                ("destinationIpv6CidrBlock", &route.v6)
            } else {
                ("destinationCidrBlock", &route.v4)
            };
            let target = if route.transit() {
                "transitGatewayId"
            } else {
                "gatewayId"
            };
            out.push_str("<item>");
            if !destination.is_empty() {
                let _ = write!(out, "<{name}>{}</{name}>", escape(destination));
            }
            if !route.gateway.is_empty() {
                let _ = write!(out, "<{target}>{}</{target}>", escape(&route.gateway));
            }
            let _ = write!(
                out,
                "<origin>{}</origin><state>{}</state></item>",
                route.origin, route.state
            );
        }
        out.push_str("</routeSet><associationSet>");
        for a in &self.associations {
            let _ = write!(
                out,
                "<item><routeTableAssociationId>{}</routeTableAssociationId><routeTableId>{}</routeTableId>",
                escape(&a.id),
                self.id
            );
            if !a.subnet.is_empty() {
                let _ = write!(out, "<subnetId>{}</subnetId>", escape(&a.subnet));
            }
            if !a.gateway.is_empty() {
                let _ = write!(out, "<gatewayId>{}</gatewayId>", escape(&a.gateway));
            }
            let _ = write!(out, "<main>{}</main>", a.main);
            if a.main {
                out.push_str("<associationState><state>associated</state></associationState>");
            }
            out.push_str("</item>");
        }
        out.push_str("</associationSet><tagSet>");
        for (k, v) in &self.tags {
            let _ = write!(
                out,
                "<item><key>{}</key><value>{}</value></item>",
                escape(k),
                escape(v)
            );
        }
        out.push_str("</tagSet><propagatingVgwSet>");
        for gateway in &self.propagating {
            let _ = write!(
                out,
                "<item><gatewayId>{}</gatewayId></item>",
                escape(gateway)
            );
        }
        out.push_str("</propagatingVgwSet></item>");
    }
}
impl Query {
    pub(super) fn read<'k>(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        key: impl Fn() -> Result<&'k [u8; 32]>,
        actor: [&str; 3],
    ) -> Result<String> {
        let paged = self.size.is_some() || self.token.is_some();
        if paged && actor.iter().any(|s| s.is_empty()) {
            return Err(Failure::denied(
                "UnauthorizedOperation",
                "A verified local actor is required for a route table page.",
            ));
        }
        let tables = projection::tables(tx, region).map_err(|_| internal())?;
        let (rows, next) = if let Some(id) = &self.exact {
            let found = tables.iter().find(|t| &t.id == id).ok_or_else(|| {
                Failure::invalid(
                    "InvalidRouteTableID.NotFound",
                    "The route table does not exist in this region.",
                )
            })?;
            (vec![found], None)
        } else {
            let selected = tables
                .iter()
                .filter(|t| {
                    self.subnets.is_empty()
                        || t.associations
                            .iter()
                            .any(|a| !a.main && self.subnets.contains(&a.subnet))
                })
                .collect::<Vec<_>>();
            if self.token.is_none() && self.size.is_none_or(|n| n >= selected.len()) {
                (selected, None)
            } else {
                self.page(&tables, selected, region, key, actor)?
            }
        };
        let mut out = String::new();
        if let Some(token) = next {
            let _ = write!(out, "<nextToken>{token}</nextToken>");
        }
        out.push_str("<routeTableSet>");
        // Account for the fixed EC2 response envelope emitted by handle.
        let envelope=r#"<DescribeRouteTablesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>ec2-local-0000000000000000</requestId></routeTableSet></DescribeRouteTablesResponse>"#.len();
        let limit = if self.exact.is_some() {
            512 << 10
        } else if paged {
            16 << 20
        } else {
            usize::MAX
        };
        for table in rows {
            table.xml(&mut out);
            if out.len() + envelope > limit {
                return Err(internal());
            }
        }
        out.push_str("</routeTableSet>");
        Ok(out)
    }
}

#[cfg(not(target_family = "wasm"))]
pub(super) fn repair_tables(
    tx: &Transaction<'_>,
    region: &str,
) -> std::result::Result<Vec<(String, String)>, &'static str> {
    Ok(projection::tables(tx, region)
        .map_err(|_| {
            if association::inventory(tx, region).is_err() {
                "inconsistent native route table association state"
            } else {
                "inconsistent detached native route table state"
            }
        })?
        .into_iter()
        .map(|t| (t.id, t.vpc))
        .collect())
}
