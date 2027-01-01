//! Ordered field edits and document replacement for DocumentDB.
use super::{
    Error, Result, Work,
    bson::{self, B, Doc},
    query, storable, work_error,
};
pub(super) mod change;
use change::Change;
#[cfg(test)]
mod tests;

const PADDING: usize = 10_000;
pub struct Update {
    pub replaces: bool,
    document: Doc,
    edits: Vec<(Vec<String>, Change)>,
}

pub fn parse(w: &mut Work, v: &B) -> Result<Update> {
    let d = match v {
        B::Doc(d) => d,
        B::Array(_) => {
            return Err(Error(
                303,
                "Feature not supported: an update with an aggregation pipeline".into(),
            ));
        }
        _ => return Err(Error(9, "An update needs a document.".into())),
    };
    if query::operators(v).is_none() {
        storable(d)?;
        return Ok(Update {
            replaces: true,
            document: d.clone(),
            edits: vec![],
        });
    }
    let mut edits = Vec::new();
    for (operator, value) in d {
        let op = operator.as_str();
        if !matches!(
            op,
            "$set"
                | "$setOnInsert"
                | "$unset"
                | "$inc"
                | "$mul"
                | "$min"
                | "$max"
                | "$push"
                | "$addToSet"
                | "$pop"
                | "$pull"
        ) {
            return Err(Error(
                303,
                format!("Feature not supported: the update operator '{op:.128}'"),
            ));
        }
        let B::Doc(fields) = value else {
            return Err(Error(
                9,
                format!("Modifiers operate on fields but we found another type for '{op}'."),
            ));
        };
        for (name, value) in fields {
            if !w.spend(50) {
                return Err(work_error());
            }
            let mut path = vec![];
            for part in name.split('.') {
                if part.is_empty() {
                    return Err(Error(
                        56,
                        format!(
                            "The update path '{name:.128}' contains an empty field name, which is not allowed."
                        ),
                    ));
                }
                if part == "$" || part.starts_with("$[") {
                    return Err(Error(
                        303,
                        format!("Feature not supported: the positional operator in '{name:.128}'"),
                    ));
                }
                if part.starts_with('$') {
                    return Err(Error(
                        52,
                        format!(
                            "The dollar ($) prefixed field '{part:.128}' is not valid for storage."
                        ),
                    ));
                }
                if path.len() <= 200 {
                    path.push(part.to_owned())
                }
            }
            if path.len() > 200 {
                return Err(Error(
                    15,
                    "A document is nested more than 200 levels deep.".into(),
                ));
            }
            edits.push((path, Change::parse(w, op, value)?));
        }
    }
    edits.sort_by(|a, b| query::order(&a.0, &b.0));
    for pair in edits.windows(2) {
        let (a, b) = (&pair[0].0, &pair[1].0);
        if b.starts_with(a) {
            return Err(Error(
                40,
                format!(
                    "Updating the path '{:.128}' would create a conflict at '{:.128}'",
                    b.join("."),
                    a.join(".")
                ),
            ));
        }
    }
    Ok(Update {
        replaces: false,
        document: vec![],
        edits,
    })
}

impl Update {
    pub fn apply(&self, w: &mut Work, d: Doc, inserting: bool) -> Result<Doc> {
        if self.replaces {
            let mut out = self.document.clone();
            let id = bson::get(&d, "_id");
            if !matches!(id, B::None) && !out.iter().any(|(k, _)| k == "_id") {
                out.insert(0, ("_id".into(), id.clone()));
            }
            return Ok(out);
        }
        let mut root = B::Doc(d);
        for (path, change) in &self.edits {
            if matches!(change, Change::Insert(_)) && !inserting {
                continue;
            }
            let create = !matches!(change, Change::Unset | Change::Pull(_) | Change::Pop(_));
            edit(w, &mut root, path, create, |w, old| change.apply(w, old))?;
            if w.exhausted() {
                return Err(work_error());
            }
        }
        let B::Doc(out) = root else {
            unreachable!("edits always have a field path")
        };
        Ok(out)
    }
}

// Use B::None for a missing field. Unsetting an array item preserves positions.
pub fn edit(
    w: &mut Work,
    v: &mut B,
    path: &[String],
    create: bool,
    change: impl FnOnce(&mut Work, &mut B) -> Result<()>,
) -> Result<()> {
    let Some((name, tail)) = path.split_first() else {
        return change(w, v);
    };
    if matches!(v, B::None) && create {
        *v = B::Doc(vec![])
    }
    match v {
        B::Doc(d) => {
            w.spend(d.len());
            if let Some(i) = d.iter().position(|(k, _)| k == name) {
                edit(w, &mut d[i].1, tail, create, change)?;
                if matches!(d[i].1, B::None) {
                    d.remove(i);
                }
            } else {
                let mut item = B::None;
                edit(w, &mut item, tail, create, change)?;
                if !matches!(item, B::None) {
                    d.push((name.clone(), item));
                }
            }
            return Ok(());
        }
        B::Array(a) if query::position(name).is_some() => {
            let index = query::position(name).unwrap();
            if let Some(item) = a.get_mut(index) {
                edit(w, item, tail, create, change)?;
                if matches!(item, B::None) {
                    *item = B::Null
                }
            } else if create {
                if index > a.len() + PADDING {
                    return Err(Error(
                        2,
                        format!(
                            "The simulator adds at most {PADDING} elements to an array before the one that an update sets."
                        ),
                    ));
                }
                if !w.spend(32 * (index - a.len())) {
                    return Err(work_error());
                }
                let mut item = B::None;
                edit(w, &mut item, tail, create, change)?;
                a.resize(index, B::Null);
                a.push(item);
            }
            return Ok(());
        }
        _ => (),
    }
    if create {
        Err(Error(
            28,
            format!("Cannot create field '{name:.128}' in an element that is not a document"),
        ))
    } else {
        Ok(())
    }
}
