//! DescribeVpcs and DescribeSubnets request selection. The caller has already decoded the Query
//! fields and checks DryRun and authorization before listing resources.
use super::{Failure, Result, store::Resource, subnet::Subnet};
use std::collections::{BTreeMap, BTreeSet};

pub(super) mod blocks;
pub(super) mod filters;
use base64::{Engine, engine::general_purpose::STANDARD};
use filters::Filter;
use sha2::{Digest, Sha256};

struct Listing {
    action: &'static str,
    member: &'static str,
    malformed: &'static str,
    missing: &'static str,
    valid_id: fn(&str) -> bool,
    filters: &'static [&'static str],
    aliases: &'static [(&'static str, &'static str)],
}
fn hex(digits: &str) -> bool {
    digits
        .bytes()
        .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}
const VPCS: Listing = Listing {
    action: "DescribeVpcs",
    member: "VpcId",
    malformed: "InvalidVpcID.Malformed",
    missing: "InvalidVpcID.NotFound",
    valid_id: |value| {
        value
            .strip_prefix("vpc-")
            .is_some_and(|digits| (8..=17).contains(&digits.len()) && hex(digits))
    },
    filters: filters::VPC,
    aliases: &[("cidr-block", "cidr"), ("isDefault", "is-default")],
};
const SUBNETS: Listing = Listing {
    action: "DescribeSubnets",
    member: "SubnetId",
    malformed: "InvalidSubnetID.Malformed",
    missing: "InvalidSubnetID.NotFound",
    valid_id: |value| {
        value
            .strip_prefix("subnet-")
            .is_some_and(|digits| matches!(digits.len(), 8 | 17) && hex(digits))
    },
    filters: filters::SUBNET,
    aliases: &[
        ("availabilityZone", "availability-zone"),
        ("availabilityZoneId", "availability-zone-id"),
        ("cidr", "cidr-block"),
        ("cidrBlock", "cidr-block"),
        ("defaultForAz", "default-for-az"),
    ],
};
pub(super) struct Selection {
    listing: &'static Listing,
    pub(super) dry_run: bool,
    ids: Vec<String>,
    filters: Vec<Filter>,
    limit: usize,
    token: String,
}

fn invalid(message: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", message)
}

fn index(raw: &str, width: usize) -> Option<usize> {
    if raw.len() > width || raw.starts_with('0') || !raw.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    raw.parse().ok()
}

pub(super) fn parse(fields: &BTreeMap<String, Vec<String>>) -> Result<Selection> {
    parse_network(fields, &VPCS)
}
pub(super) fn parse_subnet(fields: &BTreeMap<String, Vec<String>>) -> Result<Selection> {
    parse_network(fields, &SUBNETS)
}
fn parse_network(
    fields: &BTreeMap<String, Vec<String>>,
    listing: &'static Listing,
) -> Result<Selection> {
    let mut ids = BTreeMap::new();
    let mut members = filters::Members::default();
    let mut dry_run = false;
    let mut limit = 1000;
    let mut token = String::new();
    for (key, values) in fields {
        let [value] = values.as_slice() else {
            return Err(invalid(&format!("Parameter {key} must be sent once.")));
        };
        match key.as_str() {
            "Action" | "Version" => {}
            "DryRun" => {
                dry_run = value
                    .parse()
                    .map_err(|_| invalid("DryRun must be true or false."))?
            }
            "MaxResults" => {
                limit = index(value, 4)
                    .filter(|n| (5..=1000).contains(n))
                    .ok_or_else(|| {
                        Failure::invalid(
                            "InvalidMaxResults",
                            "MaxResults must be an integer from 5 to 1000.",
                        )
                    })?
            }
            "NextToken" => token = value.clone(),
            _ => {
                if let Some(i) = key
                    .strip_prefix(listing.member)
                    .and_then(|s| s.strip_prefix('.'))
                    .and_then(|s| index(s, 3))
                {
                    if !(listing.valid_id)(value) {
                        return Err(Failure::invalid(
                            listing.malformed,
                            &format!("Invalid id: \"{value}\"."),
                        ));
                    }
                    ids.insert(i, value.clone());
                } else if !members.take(key, value) {
                    return Err(Failure::invalid(
                        "UnsupportedOperation",
                        &format!(
                            "Parameter {key} is not supported by local {}.",
                            listing.action
                        ),
                    ));
                }
            }
        }
    }
    if ids.keys().copied().ne(1..=ids.len()) {
        return Err(invalid(&format!(
            "{} must be numbered from 1 without gaps.",
            listing.member
        )));
    }
    Ok(Selection {
        listing,
        dry_run,
        ids: ids.into_values().collect(),
        filters: members.parse(listing.filters, listing.aliases)?,
        limit,
        token,
    })
}

impl Selection {
    // Go shares the EBS cursor layout here. It binds the region and ordered,
    // canonical filter names and original values, but not the page size or IDs.
    fn scope(&self, region: &str) -> String {
        let mut scope = vec![self.listing.action, region];
        for f in &self.filters {
            scope.extend(["filter", f.name.as_str()]);
            scope.extend(f.values.iter().map(String::as_str));
        }
        crate::parameters::wire::encode(&scope)
    }
}

fn cursor(scope: &str, position: i64, expires: i64) -> String {
    let mut bytes = [0u8; 48];
    bytes[..8].copy_from_slice(&expires.to_be_bytes());
    bytes[8..16].copy_from_slice(&position.to_be_bytes());
    let digest = Sha256::new()
        .chain_update(&bytes[..16])
        .chain_update(scope.as_bytes())
        .finalize();
    bytes[16..].copy_from_slice(&digest);
    STANDARD.encode(bytes)
}

fn position(scope: &str, token: &str, now: i64) -> Result<i64> {
    if token.is_empty() {
        return Ok(0);
    }
    let bad = || {
        Failure::invalid(
            "InvalidNextToken",
            "The page token is expired or belongs to another request.",
        )
    };
    if token.len() != 64 {
        return Err(bad());
    }
    let mut bytes = [0u8; 48];
    if STANDARD
        .decode_slice(token, &mut bytes)
        .map_err(|_| bad())?
        != 48
    {
        return Err(bad());
    }
    let expires = i64::from_be_bytes(bytes[..8].try_into().map_err(|_| bad())?);
    let after = i64::from_be_bytes(bytes[8..16].try_into().map_err(|_| bad())?);
    if now >= expires || cursor(scope, after, expires) != token {
        return Err(bad());
    }
    Ok(after)
}

pub(super) fn choose(
    q: Selection,
    region: &str,
    items: Vec<Resource>,
    now_ms: i64,
) -> Result<(Vec<Resource>, String)> {
    choose_network(q, region, items, now_ms, |v| &v.id, Filter::selected)
}

pub(super) fn choose_subnets(
    q: Selection,
    region: &str,
    items: Vec<Subnet>,
    now_ms: i64,
) -> Result<(Vec<Subnet>, String)> {
    choose_network(q, region, items, now_ms, |v| &v.id, Filter::subnet)
}

fn choose_network<T>(
    q: Selection,
    region: &str,
    items: Vec<T>,
    now_ms: i64,
    id_of: fn(&T) -> &str,
    selected: fn(&Filter, &T) -> bool,
) -> Result<(Vec<T>, String)> {
    let ids: BTreeSet<_> = q.ids.iter().map(String::as_str).collect();
    for id in &q.ids {
        if !items.iter().any(|item| id_of(item) == id.as_str()) {
            return Err(Failure::invalid(
                q.listing.missing,
                &format!("The ID '{id}' does not exist"),
            ));
        }
    }
    let now = now_ms.div_euclid(1000);
    let scope = q.scope(region);
    let after = position(&scope, &q.token, now)?;
    let mut out = Vec::new();
    let mut last = 0;
    for (i, item) in items.into_iter().enumerate() {
        let seq = (i + 1) as i64;
        if seq <= after
            || (!ids.is_empty() && !ids.contains(id_of(&item)))
            || !q.filters.iter().all(|f| selected(f, &item))
        {
            continue;
        }
        if out.len() == q.limit {
            return Ok((out, cursor(&scope, last, now + 3600)));
        }
        last = seq;
        out.push(item);
    }
    Ok((out, String::new()))
}

#[cfg(test)]
mod tests {
    use super::*;
    fn fields(values: &[(&str, &str)]) -> BTreeMap<String, Vec<String>> {
        values
            .iter()
            .map(|&(k, v)| (k.into(), vec![v.into()]))
            .collect()
    }

    #[test]
    fn filter_aliases_bind_the_scope_and_expiry_is_exclusive() {
        let q = parse(&fields(&[
            ("Filter.1.Name", "cidr-block"),
            ("Filter.1.Value.1", "10.*"),
            ("Filter.2.Name", "isDefault"),
            ("Filter.2.Value.1", "false"),
            ("MaxResults", "5"),
            ("DryRun", "true"),
        ]))
        .ok()
        .unwrap();
        assert!(q.dry_run);
        let scope = q.scope("us-east-1");
        assert_eq!(
            scope,
            r#"["DescribeVpcs","us-east-1","filter","cidr","10.*","filter","is-default","false"]"#
        );
        let token = cursor(&scope, 7, 3601);
        assert_eq!(position(&scope, &token, 3600).ok(), Some(7));
        assert!(position(&scope, &token, 3601).is_err());
        assert!(position(&q.scope("us-west-2"), &token, 3600).is_err());
    }

    #[test]
    fn id_and_filter_indices_and_limits() {
        for (k, v) in [
            ("VpcId.2", "vpc-00000001"),
            ("VpcId.01", "vpc-00000001"),
            ("VpcId.1", "vpc-ABCDEF10"),
            ("MaxResults", "05"),
            ("MaxResults", "1001"),
            ("DryRun", "1"),
        ] {
            assert!(parse(&fields(&[(k, v)])).is_err());
        }
        let q = parse(&fields(&[("VpcId.1", "vpc-00000001")])).ok().unwrap();
        assert!(choose(q, "us-east-1", Vec::new(), 0).is_err());
        let mut f = fields(&[("Filter.1.Name", "vpc-id"), ("Filter.1.Value.2", "x")]);
        assert!(parse(&f).is_err());
        for n in 1..=4 {
            f.insert(format!("Filter.1.Value.{n}"), vec!["?".repeat(250)]);
        }
        assert!(parse(&f).is_ok());
        f.insert("Filter.1.Value.5".into(), vec!["*".into()]);
        assert!(parse(&f).is_err());
    }

    fn subnet(n: u8) -> Subnet {
        Subnet {
            id: format!("subnet-{n:08x}"),
            vpc: "vpc-00000001".into(),
            az: "us-east-1a".into(),
            zone_id: "use1-az1".into(),
            cidr: format!("10.0.{n}.0/24"),
            public_ipv4: (n != 1).then_some(n == 2),
            arn: format!("arn:aws:ec2:us-east-1:000000000000:subnet/subnet-{n:08x}"),
            ipv6: vec![("subnet-cidr-assoc-00000001".into(), "2001:db8::/64".into())],
            tags: BTreeMap::from([("Name".into(), "雪".into())]),
        }
    }

    #[test]
    fn subnet_aliases_and_paging_follow_original_positions() {
        let mut f = fields(&[("MaxResults", "5")]);
        for (i, (name, value)) in [
            ("availabilityZone", "us-east-*"),
            ("availabilityZoneId", "use1-az1"),
            ("cidrBlock", "10.*"),
            ("defaultForAz", "false"),
            ("map-public-ip-on-launch", "false"),
            ("tag:Name", "雪"),
            ("ipv6-cidr-block-association.state", "associated"),
            (
                "ipv6-cidr-block-association.association-id",
                "subnet-cidr-*",
            ),
            (
                "ipv6-cidr-block-association.ipv6-cidr-block",
                "2001:db8::/64",
            ),
            ("subnet-arn", "*:subnet/*"),
            ("vpc-id", "vpc-00000001"),
        ]
        .iter()
        .enumerate()
        {
            f.insert(format!("Filter.{}.Name", i + 1), vec![(*name).into()]);
            f.insert(format!("Filter.{}.Value.1", i + 1), vec![(*value).into()]);
        }
        let q = parse_subnet(&f).unwrap();
        let scope = q.scope("us-east-1");
        let items = || (1..=7).map(subnet).collect();
        let (first, token) = choose_subnets(q, "us-east-1", items(), 1000).unwrap();
        assert_eq!(first.len(), 5);
        assert_eq!(first[0].id, subnet(1).id);
        assert_eq!(first[4].id, subnet(6).id);
        assert_eq!(position(&scope, &token, 2).unwrap(), 6);
        f.insert("Filter.3.Name".into(), vec!["cidr".into()]);
        f.insert("NextToken".into(), vec![token]);
        let (last, end) =
            choose_subnets(parse_subnet(&f).unwrap(), "us-east-1", items(), 2000).unwrap();
        assert_eq!(last.len(), 1);
        assert_eq!(last[0].id, subnet(7).id);
        assert!(end.is_empty());
    }

    #[test]
    fn subnet_specific_ids_filters_and_token_scope() {
        for (key, value) in [
            ("SubnetId.1", "subnet-012345678"),
            ("SubnetId.2", "subnet-01234567"),
            ("VpcId.1", "vpc-01234567"),
        ] {
            assert!(parse_subnet(&fields(&[(key, value)])).is_err());
        }
        assert!(
            parse_subnet(&fields(&[
                ("Filter.1.Name", "isDefault"),
                ("Filter.1.Value.1", "false")
            ]))
            .is_err()
        );
        let q = parse_subnet(&fields(&[("SubnetId.1", "subnet-0123456789abcdef0")])).unwrap();
        assert_eq!(
            choose_subnets(q, "us-east-1", vec![], 1000)
                .unwrap_err()
                .code,
            "InvalidSubnetID.NotFound"
        );
        let scope = parse(&fields(&[])).unwrap().scope("us-east-1");
        let token = cursor(&scope, 1, 3601);
        let q = parse_subnet(&fields(&[("NextToken", &token)])).unwrap();
        assert_eq!(
            choose_subnets(q, "us-east-1", vec![subnet(1)], 1000)
                .unwrap_err()
                .code,
            "InvalidNextToken"
        );
    }
}
