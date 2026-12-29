//! ec2_internet_gateway_page.go. Bind the requested size, not the capped
//! number of rows on the wire, and sign only when a token is needed.
use super::{Failure, Gateway, Host, OWNER, Result, RoutePages, internal};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as URL};
use hmac::{Hmac, KeyInit, Mac};
use sha2::{Digest, Sha256};
const LIMIT: usize = 100;
pub(super) fn invalid() -> Failure {
    Failure::invalid(
        "InvalidNextToken",
        "The internet gateway page token is invalid or no longer current; start a new list.",
    )
}
fn field(out: &mut impl sha2::digest::Update, s: &str) {
    out.update(&(s.len() as u32).to_be_bytes());
    out.update(s.as_bytes());
}
fn snapshot(rows: &[Gateway]) -> [u8; 32] {
    let mut out = Sha256::new();
    out.update((rows.len() as u32).to_be_bytes());
    for row in rows {
        for value in [row.id.as_str(), OWNER, row.managed_by] {
            field(&mut out, value);
        }
        out.update(u32::from(row.vpc.is_some()).to_be_bytes());
        if let Some(vpc) = &row.vpc {
            field(&mut out, vpc);
            field(&mut out, "available");
        }
        out.update((row.tags.len() as u32).to_be_bytes());
        for (key, value) in &row.tags {
            field(&mut out, key);
            field(&mut out, value);
        }
    }
    out.finalize().into()
}

pub(super) fn select<'a>(
    rows: &'a [Gateway],
    size: Option<usize>,
    token: Option<&str>,
    host: &dyn Host,
    region: &str,
    pages: RoutePages<'_>,
) -> Result<(&'a [Gateway], Option<String>)> {
    if size.is_none() && token.is_none() {
        return Ok((rows, None));
    }
    if rows.len() > 1000 {
        return Err(internal());
    }
    if token.is_none() && size.is_some_and(|s| rows.len() <= s.min(LIMIT)) {
        return Ok((rows, None));
    }
    let snapshot = snapshot(rows);
    let mac = |body: &[u8]| -> Result<Hmac<Sha256>> {
        let key = if let Some(key) = pages.gateway_key.get() {
            key
        } else {
            let mut key = [0; 32];
            host.random(&mut key).map_err(|_| internal())?;
            pages.gateway_key.get_or_init(|| key)
        };
        let mut mac = Hmac::<Sha256>::new_from_slice(key).map_err(|_| internal())?;
        field(
            &mut mac,
            "tenkacloud/ec2/DescribeInternetGateways/2016-11-15/unfiltered/v1",
        );
        field(&mut mac, region);
        for value in pages.actor {
            field(&mut mac, value);
        }
        mac.update(&snapshot);
        mac.update(body);
        Ok(mac)
    };
    let (size, start) = if let Some(token) = token {
        let raw = URL.decode(token).map_err(|_| invalid())?;
        if raw.len() != 36 || URL.encode(&raw) != token {
            return Err(invalid());
        }
        let (body, sig) = raw.split_at(4);
        mac(body)?.verify_slice(sig).map_err(|_| invalid())?;
        let n = usize::from(u16::from_be_bytes([body[0], body[1]]));
        let start = usize::from(u16::from_be_bytes([body[2], body[3]]));
        if !(5..=1000).contains(&n)
            || size.is_some_and(|s| s != n)
            || start == 0
            || start >= rows.len()
            || !start.is_multiple_of(n.min(LIMIT))
        {
            return Err(invalid());
        }
        (n, start)
    } else {
        (size.ok_or_else(invalid)?, 0)
    };
    let end = (start + size.min(LIMIT)).min(rows.len());
    let next = if end < rows.len() {
        let mut body = Vec::with_capacity(36);
        body.extend_from_slice(&(size as u16).to_be_bytes());
        body.extend_from_slice(&(end as u16).to_be_bytes());
        let sig = mac(&body)?.finalize().into_bytes();
        body.extend_from_slice(&sig);
        Some(URL.encode(body))
    } else {
        None
    };
    Ok((&rows[start..end], next))
}

#[test]
fn pages_follow_the_same_actor_snapshot_and_size() {
    use std::{sync::OnceLock, time::Duration};
    use tenka_sim_core::Task;
    struct Fixture;
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            0
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
            b.fill(7);
            Ok(())
        }
        fn log(&self, _: &str) {}
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
    }
    let mut rows: Vec<_> = (0..6)
        .map(|n| Gateway {
            managed_by: "ec2",
            id: format!("igw-{n:017x}"),
            vpc: None,
            tags: Default::default(),
        })
        .collect();
    let key = OnceLock::new();
    let gateway_key = OnceLock::new();
    let pages = |actor| RoutePages {
        key: &key,
        gateway_key: &gateway_key,
        actor: ["local", actor, "admin"],
    };
    let (first, token) = select(&rows, Some(5), None, &Fixture, "us-east-1", pages("one")).unwrap();
    assert_eq!(first.len(), 5);
    assert!(key.get().is_none());
    let token = token.unwrap();
    let next = |items: &[Gateway], size, actor| {
        select(
            items,
            size,
            Some(&token),
            &Fixture,
            "us-east-1",
            pages(actor),
        )
        .map(|(page, next)| (page.len(), next))
    };
    assert_eq!(next(&rows, None, "one").unwrap(), (1, None));
    assert!(next(&rows, Some(6), "one").is_err());
    assert!(next(&rows, None, "two").is_err());
    rows[5].vpc = Some("vpc-11111111111111111".into());
    assert!(next(&rows, None, "one").is_err());
}
