use super::*;
use std::{cmp::Ordering, collections::BTreeSet};

pub(super) enum Change {
    Set(B),
    Insert(B),
    Unset,
    Calculate(B, bool),
    Bound(B, Ordering),
    Add(Vec<B>, bool),
    Pop(bool),
    Pull(Predicate),
}
pub(super) enum Predicate {
    Query(query::Query),
    Condition(query::Condition),
}

fn items(value: &B) -> Result<Vec<B>> {
    let Some(d) = query::operators(value) else {
        return Ok(vec![value.clone()]);
    };
    let mut found = None;
    let mut extra = None;
    for (k, v) in d {
        if k == "$each" && found.is_none() {
            if !matches!(v, B::Array(_) | B::Null) {
                return Err(Error(
                    14,
                    "The field '$each' of $push has the wrong type.".into(),
                ));
            }
            found = Some(v);
        } else if extra.is_none() {
            extra = Some(k)
        }
    }
    if let Some(k) = extra {
        return Err(Error(
            303,
            format!("Feature not supported: $push option '{k:.128}'"),
        ));
    }
    match found {
        Some(B::Array(a)) => Ok(a.clone()),
        _ => Err(Error(14, "The argument to $each must be an array".into())),
    }
}

impl Change {
    pub(super) fn parse(w: &mut Work, op: &str, v: &B) -> Result<Self> {
        Ok(match op {
            "$set" => Self::Set(v.clone()),
            "$setOnInsert" => Self::Insert(v.clone()),
            "$unset" => Self::Unset,
            "$inc" | "$mul" => {
                if double(v).is_none() {
                    return Err(Error(14,"Cannot increment or multiply with a value that is not a double or an integer. The simulator does not calculate with Decimal128.".into()));
                }
                Self::Calculate(v.clone(), op == "$mul")
            }
            "$min" | "$max" => Self::Bound(
                v.clone(),
                if op == "$min" {
                    Ordering::Less
                } else {
                    Ordering::Greater
                },
            ),
            "$push" | "$addToSet" => Self::Add(items(v)?, op == "$addToSet"),
            "$pop" => match query::whole(v) {
                Some(n @ (-1 | 1)) => Self::Pop(n == 1),
                _ => return Err(Error(9, "$pop expects 1 or -1".into())),
            },
            "$pull" => {
                let predicate = if let B::Doc(d) = v
                    && query::operators(v).is_none()
                {
                    Predicate::Query(query::Query::new(w, d)?)
                } else {
                    Predicate::Condition(query::Condition::new(w, v)?)
                };
                Self::Pull(predicate)
            }
            _ => unreachable!("validated update operator"),
        })
    }
    pub(super) fn apply(&self, w: &mut Work, old: &mut B) -> Result<()> {
        match self {
            Self::Set(v) | Self::Insert(v) => *old = v.clone(),
            Self::Unset => *old = B::None,
            Self::Bound(v, order) => {
                if matches!(old, B::None) || bson::compare(v, old) == *order {
                    *old = v.clone()
                }
            }
            Self::Calculate(v, mul) => {
                let prior = if matches!(old, B::None) {
                    &B::Int(0)
                } else {
                    &*old
                };
                *old = calculate(prior, v, *mul).ok_or_else(|| {
                    if integer(prior).is_some() {
                        Error(2, "The result does not fit into a 64-bit integer.".into())
                    } else {
                        Error(
                            14,
                            "Cannot calculate with a field that is not a double or an integer."
                                .into(),
                        )
                    }
                })?;
            }
            Self::Add(items, set) => {
                if matches!(old, B::None) {
                    *old = B::Array(vec![])
                }
                let B::Array(list) = old else {
                    return Err(Error(
                        2,
                        "The field must be an array for $push and $addToSet.".into(),
                    ));
                };
                if *set {
                    let mut held = BTreeSet::new();
                    let mut fresh = |v: &B| {
                        let key = bson::key(v);
                        w.spend(1 + key.len()) && held.insert(key)
                    };
                    for v in list.iter() {
                        fresh(v);
                    }
                    list.extend(items.iter().filter(|v| fresh(v)).cloned());
                } else {
                    list.extend_from_slice(items)
                }
            }
            Self::Pop(end) => match old {
                B::None => (),
                B::Array(a) if a.is_empty() => (),
                B::Array(a) => {
                    if *end {
                        a.pop();
                    } else {
                        a.remove(0);
                    }
                }
                _ => return Err(Error(14, "The field must be an array for $pop.".into())),
            },
            Self::Pull(predicate) => match old {
                B::None => (),
                B::Array(a) => a.retain(|item| {
                    !w.spend(1)
                        || !match predicate {
                            Predicate::Query(q) => matches!(item,B::Doc(d) if q.matches(w,d)),
                            Predicate::Condition(c) => c.single(w, item),
                        }
                }),
                _ => return Err(Error(2, "Cannot apply $pull to a non-array value".into())),
            },
        }
        Ok(())
    }
}

fn integer(v: &B) -> Option<i64> {
    match v {
        B::Int(n) => Some(i64::from(*n)),
        B::Long(n) => Some(*n),
        _ => None,
    }
}
pub(in crate::docdb) fn double(v: &B) -> Option<f64> {
    match v {
        B::Double(x) => Some(*x),
        _ => integer(v).map(|x| x as f64),
    }
}
pub(in crate::docdb) fn calculate(a: &B, b: &B, mul: bool) -> Option<B> {
    if let (Some(x), Some(y)) = (integer(a), integer(b)) {
        let n = if mul {
            x.checked_mul(y)?
        } else {
            x.checked_add(y)?
        };
        if matches!((a, b), (B::Int(_), B::Int(_)))
            && let Ok(small) = i32::try_from(n)
        {
            return Some(B::Int(small));
        }
        return Some(B::Long(n));
    }
    let (x, y) = (double(a)?, double(b)?);
    Some(B::Double(if mul { x * y } else { x + y }))
}
