//! DescribeVpcs request selection. The caller has already decoded the Query
//! fields and checks DryRun and authorization before listing resources.
use super::{Failure, Result, store::Resource};
use std::collections::{BTreeMap, BTreeSet};

mod filters;
use base64::{Engine, engine::general_purpose::STANDARD};
use filters::Filter;
use sha2::{Digest, Sha256};

pub(super) struct Selection {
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
                if let Some(i) = key.strip_prefix("VpcId.").and_then(|s| index(s, 3)) {
                    if !value.strip_prefix("vpc-").is_some_and(|digits| {
                        (8..=17).contains(&digits.len())
                            && digits.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
                    }) {
                        return Err(Failure::invalid(
                            "InvalidVpcID.Malformed",
                            &format!("Invalid id: \"{value}\"."),
                        ));
                    }
                    ids.insert(i, value.clone());
                } else if !members.take(key, value) {
                    return Err(Failure::invalid(
                        "UnsupportedOperation",
                        &format!("Parameter {key} is not supported by local DescribeVpcs."),
                    ));
                }
            }
        }
    }
    if ids.keys().copied().ne(1..=ids.len()) {
        return Err(invalid("VpcId must be numbered from 1 without gaps."));
    }
    Ok(Selection {
        dry_run,
        ids: ids.into_values().collect(),
        filters: members.parse()?,
        limit,
        token,
    })
}

impl Selection {
    // Go shares the EBS cursor layout here. It binds the region and ordered,
    // canonical filter names and original values, but not the page size or IDs.
    fn scope(&self, region: &str) -> String {
        let mut scope = vec!["DescribeVpcs", region];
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
    let ids: BTreeSet<_> = q.ids.iter().map(String::as_str).collect();
    for id in &q.ids {
        if !items.iter().any(|item| item.id == *id) {
            return Err(Failure::invalid(
                "InvalidVpcID.NotFound",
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
            || (!ids.is_empty() && !ids.contains(item.id.as_str()))
            || !q.filters.iter().all(|f| f.selected(&item))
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
}
