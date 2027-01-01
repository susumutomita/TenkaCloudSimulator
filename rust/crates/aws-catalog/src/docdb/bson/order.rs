use super::*;
use std::cmp::Ordering;

pub fn compare(a: &B, b: &B) -> Ordering {
    let rank = order(a).cmp(&order(b));
    if !rank.is_eq() {
        return rank;
    }
    match (a, b) {
        (B::Double(_) | B::Decimal(..) | B::Long(_) | B::Int(_), _) => number::compare(a, b),
        (B::String(x), B::String(y)) => x.cmp(y),
        (B::Doc(x), B::Doc(y)) => {
            for ((k, v), (l, w)) in x.iter().zip(y) {
                let cmp = order(v)
                    .cmp(&order(w))
                    .then_with(|| k.cmp(l))
                    .then_with(|| compare(v, w));
                if !cmp.is_eq() {
                    return cmp;
                }
            }
            x.len().cmp(&y.len())
        }
        (B::Array(x), B::Array(y)) => {
            for (v, w) in x.iter().zip(y) {
                let cmp = compare(v, w);
                if !cmp.is_eq() {
                    return cmp;
                }
            }
            x.len().cmp(&y.len())
        }
        (B::Binary(s, x), B::Binary(t, y)) => (x.len(), s, x).cmp(&(y.len(), t, y)),
        (B::Id(x), B::Id(y)) => x.cmp(y),
        (B::Bool(x), B::Bool(y)) => x.cmp(y),
        (B::Date(x), B::Date(y)) => x.cmp(y),
        (B::Stamp(x), B::Stamp(y)) => x.cmp(y),
        (B::Regex(p, x), B::Regex(q, y)) => (p, x).cmp(&(q, y)),
        _ => Ordering::Equal,
    }
}
pub fn key(v: &B) -> Vec<u8> {
    let mut out = Vec::new();
    append(&mut out, v);
    out
}
fn text(out: &mut Vec<u8>, data: &[u8]) {
    let mut n = data.len();
    while n >= 128 {
        out.push(n as u8 | 128);
        n >>= 7;
    }
    out.push(n as u8);
    out.extend_from_slice(data);
}
fn append(out: &mut Vec<u8>, v: &B) {
    out.push(order(v) as u8);
    match v {
        B::Int(_) | B::Long(_) | B::Double(_) | B::Decimal(..) => {
            text(out, number::canonical(v).as_bytes())
        }
        B::String(s) => text(out, s.as_bytes()),
        B::Doc(d) => {
            for (name, value) in d {
                out.push(1);
                text(out, name.as_bytes());
                append(out, value);
            }
            out.push(0);
        }
        B::Array(a) => {
            for item in a {
                out.push(1);
                append(out, item);
            }
            out.push(0);
        }
        B::Binary(t, data) => {
            out.push(*t);
            text(out, data);
        }
        B::Id(data) => out.extend_from_slice(data),
        B::Bool(b) => out.push(u8::from(*b)),
        B::Date(n) => out.extend_from_slice(&n.to_be_bytes()),
        B::Stamp(n) => out.extend_from_slice(&n.to_be_bytes()),
        B::Regex(p, o) => {
            text(out, p.as_bytes());
            text(out, o.as_bytes());
        }
        _ => {}
    }
}
