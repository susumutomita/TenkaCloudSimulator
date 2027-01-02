use super::*;
use std::collections::BTreeSet;

#[derive(Clone, Debug)]
pub enum Expression {
    Literal(B),
    Path(Vec<String>),
    Array(Vec<Expression>),
    Document(Vec<(String, Expression)>),
}

pub fn expression(w: &mut Work, v: &B) -> Result<Expression> {
    if !w.spend(50) {
        return Err(work_error());
    }
    Ok(match v {
        B::String(s) if s.starts_with('$') => {
            let mut path = &s[1..];
            if let Some(variable) = path.strip_prefix('$') {
                let (name, rest) = variable
                    .split_once('.')
                    .map_or((variable, None), |(k, v)| (k, Some(v)));
                if !matches!(name, "ROOT" | "CURRENT") {
                    return Err(Error(
                        17276,
                        format!("Use of undefined variable: {name:.128}"),
                    ));
                }
                let Some(rest) = rest else {
                    return Ok(Expression::Path(vec![]));
                };
                path = rest;
            }
            let mut parts = Vec::new();
            for part in path.split('.') {
                if part.is_empty() || part.starts_with('$') {
                    return Err(Error(
                        16872,
                        format!("'{s:.128}' is not a valid field path"),
                    ));
                }
                parts.push(part.to_owned())
            }
            Expression::Path(parts)
        }
        B::Array(items) => Expression::Array(
            items
                .iter()
                .map(|v| expression(w, v))
                .collect::<Result<_>>()?,
        ),
        B::Doc(d) if d.len() == 1 && d[0].0 == "$literal" => Expression::Literal(d[0].1.clone()),
        B::Doc(d) => {
            let mut fields = vec![];
            let mut names = BTreeSet::new();
            for (index, (name, value)) in d.iter().enumerate() {
                if name.starts_with('$') {
                    return Err(Error(
                        168,
                        format!(
                            "Unrecognized expression '{name:.128}'. The simulator has $literal only."
                        ),
                    ));
                }
                w.spend(index);
                if name.is_empty() || name.contains('.') || !names.insert(name) {
                    return Err(Error(
                        40183,
                        format!("'{name:.128}' cannot be a field name in an expression."),
                    ));
                }
                fields.push((name.clone(), expression(w, value)?));
            }
            Expression::Document(fields)
        }
        _ => Expression::Literal(v.clone()),
    })
}

// Go can reuse a reference many times before the BSON writer or weigh checks
// size. Rust owns each result. Bound repeated deep copies BEFORE cloning, using
// a lower bound on encoded bytes ($project) or weigh units ($group).
enum Budget {
    Projection,
    Group(usize),
}
impl Budget {
    fn copy(&mut self, w: &mut Work, n: usize) -> bool {
        match self {
            Self::Projection => w.projection_spend(n),
            Self::Group(left) => {
                if *left < n {
                    w.spend((64 << 20) + 1);
                    return false;
                }
                *left -= n;
                true
            }
        }
    }
    fn document(&mut self, w: &mut Work, d: &Doc) -> bool {
        self.copy(w, 1)
            && d.iter()
                .all(|(k, v)| self.copy(w, k.len()) && self.value(w, v))
    }
    fn value(&mut self, w: &mut Work, v: &B) -> bool {
        match v {
            B::None => true,
            B::Doc(d) => self.document(w, d),
            B::Array(a) => self.copy(w, 1) && a.iter().all(|x| self.value(w, x)),
            B::String(s) | B::Regex(s, _) => self.copy(w, 1 + s.len()),
            B::Binary(_, v) => self.copy(w, 1 + v.len()),
            _ => self.copy(w, 1),
        }
    }
    fn cloned(&mut self, w: &mut Work, v: &B) -> B {
        if self.value(w, v) { v.clone() } else { B::None }
    }
}

impl Expression {
    pub fn eval(&self, w: &mut Work, root: &Doc) -> B {
        self.evaluate(w, root, &mut Budget::Projection)
    }
    pub(super) fn group_value(&self, w: &mut Work, root: &Doc) -> B {
        self.evaluate(w, root, &mut Budget::Group(64 << 20))
    }
    fn evaluate(&self, w: &mut Work, root: &Doc, budget: &mut Budget) -> B {
        if w.exhausted() {
            return B::None;
        }
        match self {
            Self::Literal(v) => budget.cloned(w, v),
            Self::Path(parts) if parts.is_empty() => {
                if budget.document(w, root) {
                    B::Doc(root.clone())
                } else {
                    B::None
                }
            }
            Self::Path(parts) => at(w, root, parts, budget),
            Self::Array(items) => {
                let mut out = vec![];
                for item in items {
                    let v = item.evaluate(w, root, budget);
                    if w.spend(32) {
                        out.push(if matches!(v, B::None) { B::Null } else { v })
                    }
                }
                B::Array(out)
            }
            Self::Document(fields) => {
                let mut out = vec![];
                for (k, field) in fields {
                    let v = field.evaluate(w, root, budget);
                    if !matches!(v, B::None) && w.spend(32) && budget.copy(w, k.len()) {
                        out.push((k.clone(), v))
                    }
                }
                B::Doc(out)
            }
        }
    }
}

fn at(w: &mut Work, d: &Doc, parts: &[String], budget: &mut Budget) -> B {
    if !w.spend(d.len() + 1) {
        return B::None;
    }
    let v = bson::get(d, &parts[0]);
    let path = &parts[1..];
    if path.is_empty() {
        return budget.cloned(w, v);
    }
    match v {
        B::Doc(doc) => at(w, doc, path, budget),
        B::Array(items) => {
            let mut out = vec![];
            for item in items {
                if !w.spend(1) {
                    break;
                }
                let B::Doc(doc) = item else {
                    // The Go type assertion supplies a nil document here.
                    w.spend(1);
                    continue;
                };
                let found = at(w, doc, path, budget);
                if !matches!(found, B::None) && w.spend(32) {
                    out.push(found)
                }
            }
            B::Array(out)
        }
        _ => B::None,
    }
}
