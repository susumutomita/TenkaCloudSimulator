//! ec2_route_table_page.go uses a process-local key and an authenticated
//! offset over the complete regional projection, including filtered-out rows.
use super::{OWNER, Query, Result, Table, internal, token_error};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as URL};
use hmac::{Hmac, KeyInit, Mac};
use sha2::{Digest, Sha256};

fn count(out: &mut Vec<u8>, n: usize) {
    out.extend_from_slice(&(n as u32).to_be_bytes());
}
fn field(out: &mut Vec<u8>, value: &str) {
    count(out, value.len());
    out.extend_from_slice(value.as_bytes());
}
fn snapshot(tables: &[Table]) -> [u8; 32] {
    let mut digest = Sha256::new();
    digest.update((tables.len() as u32).to_be_bytes());
    let mut row = Vec::new();
    for t in tables {
        row.clear();
        for s in [t.id.as_str(), &t.vpc, OWNER] {
            field(&mut row, s);
        }
        count(&mut row, t.routes.len());
        for r in &t.routes {
            let (gateway, transit) = if r.transit() {
                ("", r.gateway.as_str())
            } else {
                (r.gateway.as_str(), "")
            };
            for s in [r.v4.as_str(), &r.v6, gateway, transit, r.origin, r.state] {
                field(&mut row, s);
            }
        }
        count(&mut row, t.propagating.len());
        for g in &t.propagating {
            field(&mut row, g);
        }
        count(&mut row, t.associations.len());
        for a in &t.associations {
            let (main, state) = if a.main {
                ("true", "associated")
            } else {
                ("false", "")
            };
            for s in [a.id.as_str(), &t.id, &a.subnet, &a.gateway, main, state] {
                field(&mut row, s);
            }
        }
        count(&mut row, t.tags.len());
        for (k, v) in &t.tags {
            field(&mut row, k);
            field(&mut row, v);
        }
        digest.update(&row);
    }
    digest.finalize().into()
}

impl Query {
    pub(super) fn page<'a, 'k>(
        &self,
        all: &[Table],
        selected: Vec<&'a Table>,
        region: &str,
        key: impl Fn() -> Result<&'k [u8; 32]>,
        actor: [&str; 3],
    ) -> Result<(Vec<&'a Table>, Option<String>)> {
        let mut scope = Vec::new();
        field(
            &mut scope,
            "tenkacloud/ec2/DescribeRouteTables/2016-11-15/v1",
        );
        field(&mut scope, region);
        for s in actor {
            field(&mut scope, s);
        }
        count(&mut scope, self.subnets.len());
        for subnet in &self.subnets {
            field(&mut scope, subnet);
        }
        scope.extend_from_slice(&snapshot(all));
        let mac = |body: &[u8]| -> Result<Hmac<Sha256>> {
            let mut mac = Hmac::<Sha256>::new_from_slice(key()?).map_err(|_| internal())?;
            mac.update(&scope);
            mac.update(body);
            Ok(mac)
        };
        let (size, start) = if let Some(token) = &self.token {
            let bytes = URL.decode(token).map_err(|_| token_error())?;
            if bytes.len() != 36 || URL.encode(&bytes) != *token {
                return Err(token_error());
            }
            let (body, signature) = bytes.split_at(4);
            mac(body)?
                .verify_slice(signature)
                .map_err(|_| token_error())?;
            let size = usize::from(u16::from_be_bytes([body[0], body[1]]));
            let offset = usize::from(u16::from_be_bytes([body[2], body[3]]));
            if !(5..=100).contains(&size)
                || self.size.is_some_and(|s| s != size)
                || offset == 0
                || offset >= selected.len()
                || !offset.is_multiple_of(size)
            {
                return Err(token_error());
            }
            (size, offset)
        } else {
            (self.size.ok_or_else(token_error)?, 0)
        };
        let end = (start + size).min(selected.len());
        let next = if end < selected.len() {
            let mut body = Vec::with_capacity(36);
            body.extend_from_slice(&(size as u16).to_be_bytes());
            body.extend_from_slice(&(end as u16).to_be_bytes());
            let signature = mac(&body)?.finalize().into_bytes();
            body.extend_from_slice(&signature);
            Some(URL.encode(body))
        } else {
            None
        };
        Ok((selected[start..end].to_vec(), next))
    }
}
