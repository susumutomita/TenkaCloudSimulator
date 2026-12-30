use super::*;
use std::collections::BTreeSet;

#[derive(Clone, Copy)]
enum Values<'a> {
    Field(&'a Doc, &'a [String]),
    Single(&'a B),
}
impl Values<'_> {
    fn any(self, w: &mut Work, exact: bool, mut each: impl FnMut(&mut Work, &B) -> bool) -> bool {
        match self {
            Self::Field(d, path) => walk(w, d, path, exact, &mut each),
            Self::Single(item) => each(w, item),
        }
    }
}

pub struct Condition(Predicate);
enum Predicate {
    All(Vec<Condition>),
    Not(Box<Condition>),
    Exists,
    Compare {
        cost: usize,
        wanted: B,
        gt: bool,
        lt: bool,
        equal: bool,
    },
    In(BTreeSet<Vec<u8>>, Vec<Condition>),
    Type(BTreeSet<i32>),
    Size(i64),
    Element(Query),
    Value(Box<Condition>),
    Mod(i64, i64),
    Pattern(Box<pattern::Pattern>),
}

fn bad(message: impl Into<String>) -> Error {
    Error(2, message.into())
}
fn truncate(v: &B) -> Option<i64> {
    match v {
        B::Double(f) => whole(&B::Double(f.trunc())),
        _ => whole(v),
    }
}
fn nullable(v: &B) -> &B {
    if matches!(v, B::None) { &B::Null } else { v }
}

impl Condition {
    pub fn single(&self, w: &mut Work, v: &B) -> bool {
        self.test(w, Values::Single(v))
    }
    pub(super) fn field(&self, w: &mut Work, d: &Doc, path: &[String]) -> bool {
        self.test(w, Values::Field(d, path))
    }
    fn test(&self, w: &mut Work, values: Values<'_>) -> bool {
        use Predicate::*;
        match &self.0 {
            All(all) => all.iter().all(|c| w.spend(1) && c.test(w, values)),
            Not(c) => !c.test(w, values),
            Exists => values.any(w, true, |_, v| !matches!(v, B::None)),
            Compare {
                cost,
                wanted,
                gt,
                lt,
                equal,
            } => values.any(w, false, |w, v| {
                let v = nullable(v);
                if bson::order(v) != bson::order(wanted) {
                    return *gt && matches!(wanted, B::Min) || *lt && matches!(wanted, B::Max);
                }
                if !w.spend(*cost) {
                    return false;
                }
                let result = bson::compare(v, wanted);
                if result.is_eq() {
                    return *equal;
                }
                !bson::nan(v)
                    && !bson::nan(wanted)
                    && ((*gt && result.is_gt()) || (*lt && result.is_lt()))
            }),
            In(keys, patterns) => {
                values.any(w, false, |w, v| {
                    let key = bson::key(nullable(v));
                    w.spend(key.len()) && keys.contains(&key)
                }) || patterns.iter().any(|c| c.test(w, values))
            }
            Type(kinds) => values.any(w, false, |_, v| kinds.contains(&bson::kind(v))),
            Size(size) => values.any(
                w,
                true,
                |_, v| matches!(v,B::Array(items) if items.len() as i64==*size),
            ),
            Element(_) | Value(_) => values.any(w, true, |w, v| {
                let B::Array(items) = v else { return false };
                items.iter().any(|item| {
                    w.spend(1)
                        && match &self.0 {
                            Element(q) => matches!(item,B::Doc(d) if q.matches(w,d)),
                            Value(c) => c.single(w, item),
                            _ => false,
                        }
                })
            }),
            Mod(divisor, remainder) => values.any(w, false, |_, v| {
                truncate(v).is_some_and(|x| x.wrapping_rem(*divisor) == *remainder)
            }),
            Pattern(p) => values.any(w, false, |w, v| p.matches(w, v)),
        }
    }
    fn not(self) -> Self {
        Self(Predicate::Not(Box::new(self)))
    }
    fn compare(op: &str, v: &B) -> Self {
        Self(Predicate::Compare {
            cost: 1 + bson::key(v).len() / 8,
            wanted: v.clone(),
            gt: matches!(op, "$gt" | "$gte"),
            lt: matches!(op, "$lt" | "$lte"),
            equal: matches!(op, "$eq" | "$gte" | "$lte"),
        })
    }
    fn pattern(w: &mut Work, text: &str, options: &str) -> Result<Self> {
        Ok(Self(Predicate::Pattern(Box::new(pattern::Pattern::new(
            w, text, options,
        )?))))
    }
    pub fn new(w: &mut Work, v: &B) -> Result<Self> {
        let Some(ops) = operators(v) else {
            return match v {
                B::Regex(p, f) => Self::pattern(w, p, f),
                _ => Ok(Self::compare("$eq", v)),
            };
        };
        let mut conditions = Vec::new();
        for (op, arg) in ops {
            charge(w, CONDITION)?;
            if op == "$options" {
                if !ops.iter().any(|(k, _)| k == "$regex") {
                    return Err(bad("$options needs a $regex"));
                }
                continue;
            }
            conditions.push(Self::operator(w, op, arg, ops)?);
        }
        Ok(Self(Predicate::All(conditions)))
    }
    fn operator(w: &mut Work, op: &str, v: &B, ops: &Doc) -> Result<Self> {
        match op {
            "$eq" => Ok(Self::compare(op, v)),
            "$gt" | "$gte" | "$lt" | "$lte" | "$ne" => {
                if matches!(v, B::Regex(..)) {
                    return Err(bad(format!("Can't have RegEx as arg to {op}.")));
                }
                Ok(if op == "$ne" {
                    Self::compare("$eq", v).not()
                } else {
                    Self::compare(op, v)
                })
            }
            "$in" | "$nin" | "$all" => {
                let B::Array(list) = v else {
                    return Err(bad(format!("{op} needs an array")));
                };
                Self::listed(w, op, list)
            }
            "$exists" => {
                let present = Self(Predicate::Exists);
                Ok(
                    if matches!(v, B::Null | B::Bool(false)) || whole(v) == Some(0) {
                        present.not()
                    } else {
                        present
                    },
                )
            }
            "$type" => Self::typed(v),
            "$size" => whole(v)
                .filter(|n| *n >= 0)
                .map(|n| Self(Predicate::Size(n)))
                .ok_or_else(|| bad("$size must be a whole number that is not negative")),
            "$elemMatch" => {
                let B::Doc(d) = v else {
                    return Err(bad("$elemMatch needs an Object"));
                };
                if operators(v).is_some() && !matches!(d[0].0.as_str(), "$and" | "$or" | "$nor") {
                    Ok(Self(Predicate::Value(Box::new(Self::new(w, v)?))))
                } else {
                    Ok(Self(Predicate::Element(Query::new(w, d)?)))
                }
            }
            "$not" => {
                if !matches!(v, B::Regex(..))
                    && operators(v).is_none_or(|ops| ops.iter().any(|(op, _)| op == "$regex"))
                {
                    return Err(bad(
                        "$not needs a regex or a document of operators other than $regex",
                    ));
                }
                Ok(Self::new(w, v)?.not())
            }
            "$mod" => {
                if let B::Array(items) = v
                    && let [a, b] = items.as_slice()
                {
                    if let (Some(d), Some(r)) = (truncate(a), truncate(b))
                        && d != 0
                    {
                        return Ok(Self(Predicate::Mod(d, r)));
                    }
                    return Err(bad(
                        "malformed mod, needs numbers and a divisor other than 0",
                    ));
                }
                Err(bad("malformed mod, needs to be an array of two numbers"))
            }
            "$regex" => {
                let invalid = || bad("$regex and $options have to be strings");
                let (text, flags) = match v {
                    B::Regex(p, f) => (p, f.as_str()),
                    B::String(p) => (p, ""),
                    _ => return Err(invalid()),
                };
                let options = match bson::get(ops, "$options") {
                    B::None => flags,
                    B::String(s) => s,
                    _ => return Err(invalid()),
                };
                Self::pattern(w, text, options)
            }
            _ => Err(unsupported(op)),
        }
    }
    fn listed(w: &mut Work, op: &str, list: &[B]) -> Result<Self> {
        let mut keys = BTreeSet::new();
        let mut tests = Vec::new();
        for item in list {
            charge(w, CONDITION)?;
            if operators(item).is_some() {
                return Err(Error(
                    303,
                    format!("Feature not supported: an operator inside {op}"),
                ));
            }
            let c = Self::new(w, item)?;
            if op == "$all" || matches!(item, B::Regex(..)) {
                tests.push(c);
            }
            if op != "$all" {
                keys.insert(bson::key(item));
            }
        }
        if op == "$all" {
            let all = Self(Predicate::All(tests));
            return Ok(if list.is_empty() { all.not() } else { all });
        }
        let inside = Self(Predicate::In(keys, tests));
        Ok(if op == "$nin" { inside.not() } else { inside })
    }
    fn typed(v: &B) -> Result<Self> {
        let items = match v {
            B::Array(list) => list.as_slice(),
            _ => std::slice::from_ref(v),
        };
        if items.is_empty() {
            return Err(Error(9, "$type must match at least one type".into()));
        }
        let mut kinds = BTreeSet::new();
        for item in items {
            let code = match item {
                B::String(name) if name == "number" => {
                    kinds.extend([1, 16, 18, 19]);
                    continue;
                }
                B::String(name) => bson::type_code(name),
                _ => whole(item)
                    .and_then(|n| i32::try_from(n).ok())
                    .filter(|n| matches!(*n,-1|1..=5|7..=11|16..=19|127)),
            };
            kinds.insert(code.ok_or_else(|| bad("Unknown type in $type"))?);
        }
        Ok(Self(Predicate::Type(kinds)))
    }
}
