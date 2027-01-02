use super::*;
use crate::docdb::update::change::{calculate, double};
use std::collections::{BTreeMap, BTreeSet};

const ACCUMULATOR: usize = 128;

pub(super) struct Group {
    id: Expression,
    fields: Vec<(String, Op, Expression)>,
}
#[derive(Clone, Copy)]
enum Op {
    Sum,
    Average,
    Min,
    Max,
    First,
    Last,
    Push,
    Set,
}

impl Group {
    pub(super) fn parse(w: &mut Work, d: &Doc) -> Result<Self> {
        let id_at = d
            .iter()
            .position(|(k, _)| k == "_id")
            .ok_or_else(|| Error(15955, "a group specification must include an _id".into()))?;
        let id = expression(w, &d[id_at].1)?;
        let mut fields = vec![];
        let mut names = BTreeSet::new();
        for (i, (name, v)) in d.iter().enumerate() {
            if name == "_id" {
                if i != id_at {
                    return Err(Error(
                        15948,
                        "a group's _id may only be specified once".into(),
                    ));
                }
                continue;
            }
            w.spend(i);
            let (operator, arg) = match v {
                B::Doc(acc)
                    if acc.len() == 1
                        && !name.is_empty()
                        && !name.starts_with('$')
                        && !name.contains('.')
                        && names.insert(name) =>
                {
                    &acc[0]
                }
                _ => {
                    return Err(Error(
                        40234,
                        format!(
                            "The field '{name:.128}' of $group must have a simple name and one accumulator."
                        ),
                    ));
                }
            };
            let op = match operator.as_str() {
                "$sum" => Op::Sum,
                "$avg" => Op::Average,
                "$min" => Op::Min,
                "$max" => Op::Max,
                "$first" => Op::First,
                "$last" => Op::Last,
                "$push" => Op::Push,
                "$addToSet" => Op::Set,
                _ => {
                    return Err(Error(
                        306,
                        format!("Feature not supported: the accumulator '{operator:.128}'"),
                    ));
                }
            };
            fields.push((name.clone(), op, expression(w, arg)?));
        }
        Ok(Self { id, fields })
    }

    pub(super) fn apply(self, w: &mut Work, input: Vec<Doc>) -> Result<Vec<Doc>> {
        let mut groups = Vec::new();
        let mut by_key = BTreeMap::new();
        for d in input {
            let mut id = self.id.group_value(w, &d);
            if matches!(id, B::None) {
                id = B::Null
            }
            if !w.weigh(&id) {
                return Err(work_error());
            }
            let key = bson::key(&id);
            let index = if let Some(&index) = by_key.get(&key) {
                index
            } else {
                if !w.spend(HELD + ACCUMULATOR * self.fields.len()) {
                    return Err(work_error());
                }
                let index = groups.len();
                by_key.insert(key, index);
                let slots: Vec<_> = self.fields.iter().map(|_| Accumulator::default()).collect();
                groups.push((id, slots));
                index
            };
            for ((_, op, expr), acc) in self.fields.iter().zip(&mut groups[index].1) {
                let v = expr.group_value(w, &d);
                if !w.weigh(&v) {
                    return Err(work_error());
                }
                acc.add(w, *op, v)?;
            }
        }
        made(w, groups, |_, (id, slots)| {
            let mut d = vec![("_id".into(), id)];
            for ((name, op, _), acc) in self.fields.iter().zip(slots) {
                d.push((name.clone(), acc.result(*op)));
            }
            Ok(d)
        })
    }
}
#[derive(Default)]
struct Accumulator {
    value: Option<B>,
    n: i64,
    sum: f64,
    list: Vec<B>,
    held: BTreeSet<Vec<u8>>,
}
impl Accumulator {
    fn add(&mut self, w: &mut Work, op: Op, v: B) -> Result<()> {
        let missing = matches!(v, B::None);
        match op {
            Op::Sum | Op::Average => {
                if matches!(v, B::Decimal(..)) {
                    return Err(Error(
                        303,
                        "Feature not supported: the simulator does not calculate with Decimal128"
                            .into(),
                    ));
                }
                let Some(x) = double(&v) else { return Ok(()) };
                self.n += 1;
                self.sum += x;
                let current = self.value.as_ref().unwrap_or(&B::Int(0));
                self.value = Some(calculate(current, &v, false).unwrap_or(B::Double(self.sum)));
            }
            Op::Min | Op::Max => {
                if !missing
                    && !matches!(v, B::Null)
                    && self.value.as_ref().is_none_or(|old| {
                        let cmp = bson::compare(&v, old);
                        if matches!(op, Op::Min) {
                            cmp.is_lt()
                        } else {
                            cmp.is_gt()
                        }
                    })
                {
                    self.value = Some(v)
                }
            }
            Op::First | Op::Last => {
                if self.n == 0 || matches!(op, Op::Last) {
                    self.value = Some(if missing { B::Null } else { v })
                }
                self.n += 1;
            }
            Op::Push | Op::Set => {
                if missing {
                    return Ok(());
                }
                if matches!(op, Op::Set) {
                    let key = bson::key(&v);
                    if self.held.contains(&key) || !w.spend(ACCUMULATOR) {
                        return Ok(());
                    }
                    self.held.insert(key);
                }
                if w.spend(32) {
                    self.list.push(v)
                }
            }
        }
        Ok(())
    }
    fn result(self, op: Op) -> B {
        match op {
            Op::Sum => self.value.unwrap_or(B::Int(0)),
            Op::Average if self.n > 0 => B::Double(self.sum / self.n as f64),
            Op::Average => B::Null,
            Op::Push | Op::Set => B::Array(self.list),
            _ => self.value.unwrap_or(B::Null),
        }
    }
}
