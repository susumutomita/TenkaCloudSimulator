//! DocumentDB filters, path traversal, projections and index order.
//! Work belongs to the whole command, including compilation and each repeated traversal.
use super::{
    Error, Result, Work,
    bson::{self, B, Doc},
    work_error,
};
use std::cmp::Ordering;

mod condition;
mod pattern;
mod shape;
mod sort;
#[cfg(test)]
mod tests;
pub use condition::Condition;
pub use shape::Shape;
pub use sort::{Sort, tuples};

const CONDITION: usize = 50;
const PUT: usize = 32;

fn charge(w: &mut Work, n: usize) -> Result<()> {
    if w.spend(n) {
        Ok(())
    } else {
        Err(work_error())
    }
}

fn unsupported(op: &str) -> Error {
    Error(
        303,
        format!("Feature not supported: the query operator '{op:.128}'"),
    )
}

pub fn whole(v: &B) -> Option<i64> {
    match v {
        B::Int(_) | B::Long(_) | B::Double(_) => bson::integer(v),
        _ => None,
    }
}

pub fn position(part: &str) -> Option<usize> {
    let n = part.parse::<i64>().ok()?;
    if n.to_string() != part {
        return None;
    }
    n.try_into().ok()
}

pub fn order(a: &[String], b: &[String]) -> Ordering {
    for (x, y) in a.iter().zip(b) {
        let cmp = match (position(x), position(y)) {
            (Some(i), Some(j)) => i.cmp(&j),
            (Some(_), None) => Ordering::Less,
            (None, Some(_)) => Ordering::Greater,
            (None, None) => x.cmp(y),
        };
        if cmp.is_ne() {
            return cmp;
        }
    }
    a.len().cmp(&b.len())
}

pub fn operators(v: &B) -> Option<&Doc> {
    match v {
        B::Doc(d) if d.first().is_some_and(|(k, _)| k.starts_with('$')) => Some(d),
        _ => None,
    }
}

type Each<'a> = dyn FnMut(&mut Work, &B) -> bool + 'a;
pub fn walk(w: &mut Work, d: &Doc, path: &[String], exact: bool, each: &mut Each<'_>) -> bool {
    if !w.spend(d.len() + 1) {
        return false;
    }
    let Some((name, rest)) = path.split_first() else {
        return false;
    };
    let v = bson::get(d, name);
    match v {
        B::Array(list) if rest.is_empty() && !exact => {
            list.iter().any(|item| w.spend(1) && each(w, item)) || each(w, v)
        }
        _ if rest.is_empty() => each(w, v),
        B::Doc(sub) => walk(w, sub, rest, exact, each),
        B::Array(list) => through(w, list, rest, exact, each),
        _ => each(w, &B::None),
    }
}

fn through(w: &mut Work, list: &[B], path: &[String], exact: bool, each: &mut Each<'_>) -> bool {
    let at = position(&path[0]);
    for (i, item) in list.iter().enumerate() {
        if !w.spend(1) {
            return false;
        }
        if let B::Doc(d) = item
            && walk(w, d, path, exact, each)
        {
            return true;
        }
        if Some(i) != at {
            continue;
        }
        let found = match item {
            _ if path.len() == 1 => each(w, item),
            B::Doc(sub) => walk(w, sub, &path[1..], exact, each),
            B::Array(nested) => through(w, nested, &path[1..], exact, each),
            _ => false,
        };
        if found {
            return true;
        }
    }
    false
}

#[derive(Default)]
pub struct Query {
    pub ids: Option<Vec<Vec<u8>>>,
    tests: Vec<Test>,
}

enum Test {
    Field(Vec<String>, Condition),
    Logic {
        every: bool,
        positive: bool,
        queries: Vec<Query>,
    },
}

impl Query {
    pub fn new(w: &mut Work, filter: &Doc) -> Result<Self> {
        let mut query = Self::default();
        for (name, v) in filter {
            charge(w, CONDITION)?;
            if name == "$comment" {
                continue;
            }
            if name.starts_with('$') {
                if !matches!(name.as_str(), "$and" | "$or" | "$nor") {
                    return Err(unsupported(name));
                }
                let B::Array(items) = v else {
                    return Err(Error(2, format!("{name} must be a nonempty array")));
                };
                if items.is_empty() {
                    return Err(Error(2, format!("{name} must be a nonempty array")));
                }
                let mut queries = Vec::new();
                for item in items {
                    let B::Doc(d) = item else {
                        return Err(Error(2, format!("{name} needs an array of documents")));
                    };
                    queries.push(Self::new(w, d)?);
                }
                query.tests.push(Test::Logic {
                    every: name == "$and",
                    positive: name == "$or",
                    queries,
                });
                continue;
            }
            let cond = Condition::new(w, v)?;
            query.tests.push(Test::Field(
                name.split('.').map(str::to_owned).collect(),
                cond,
            ));
            if name == "_id"
                && let Some(ids) = ids(v)
            {
                query.ids = Some(ids);
            }
        }
        Ok(query)
    }
    pub fn matches(&self, w: &mut Work, d: &Doc) -> bool {
        self.tests.iter().all(|test| {
            w.spend(1)
                && match test {
                    Test::Field(path, c) => c.field(w, d, path),
                    Test::Logic {
                        every,
                        positive,
                        queries,
                    } => queries.iter().any(|q| q.matches(w, d) != *every) == *positive,
                }
        })
    }
}

fn ids(v: &B) -> Option<Vec<Vec<u8>>> {
    let values = match operators(v).map(Vec::as_slice) {
        Some([(op, arg)]) if op == "$eq" => return Some(vec![bson::key(arg)]),
        Some([(op, B::Array(list))]) if op == "$in" => list.as_slice(),
        Some(_) => return None,
        None => std::slice::from_ref(v),
    };
    (values.len() <= 1000 && !values.iter().any(|v| matches!(v, B::Regex(..))))
        .then(|| values.iter().map(bson::key).collect())
}

pub fn seed(w: &mut Work, out: &mut Doc, filter: &Doc, replaces: bool) -> Result<()> {
    let mut root = B::Doc(std::mem::take(out));
    let result = seed_into(w, &mut root, filter, replaces);
    if let B::Doc(d) = root {
        *out = d;
    }
    result
}

fn seed_into(w: &mut Work, root: &mut B, filter: &Doc, replaces: bool) -> Result<()> {
    for (name, v) in filter {
        if let B::Array(list) = v
            && (name == "$and" || name == "$or" && list.len() == 1)
        {
            for item in list {
                if let B::Doc(sub) = item {
                    seed_into(w, root, sub, replaces)?;
                }
            }
        }
        if name.starts_with('$') || replaces && name != "_id" && !name.starts_with("_id.") {
            continue;
        }
        let mut path: Option<Vec<String>> = None;
        let mut put = |value: &B| -> Result<()> {
            if matches!(value, B::Regex(..)) {
                return Ok(());
            }
            if path.is_none() {
                if name.bytes().filter(|c| *c == b'.').nth(199).is_some() {
                    return Err(Error(
                        15,
                        "A document is nested more than 200 levels deep.".into(),
                    ));
                }
                path = Some(name.split('.').map(str::to_owned).collect());
            }
            super::update::edit(
                w,
                root,
                path.as_deref().expect("initialized path"),
                true,
                |_, old| {
                    if !matches!(old, B::None) {
                        return Err(Error(
                            54,
                            format!(
                                "cannot infer query fields to set, path '{name:.128}' is matched twice"
                            ),
                        ));
                    }
                    *old = value.clone();
                    Ok(())
                },
            )?;
            if w.exhausted() {
                return Err(work_error());
            }
            Ok(())
        };
        if let Some(ops) = operators(v) {
            for (op, arg) in ops {
                if op == "$eq" {
                    put(arg)?;
                } else if let B::Array(list) = arg
                    && (op == "$all" || op == "$in" && list.len() == 1)
                {
                    for item in list {
                        put(item)?;
                    }
                }
            }
        } else {
            put(v)?;
        }
    }
    Ok(())
}
