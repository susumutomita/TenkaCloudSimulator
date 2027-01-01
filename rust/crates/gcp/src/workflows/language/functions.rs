//! The standard library.
use super::{
    Value,
    ground::{Ground, NODE},
    value::{List, Map, R, type_error},
};
use std::{collections::BTreeMap, sync::OnceLock};

mod data;
mod numbers;
mod text;
mod times;

pub use times::MAX_SLEEP;

/// A parameter of a function or a routine.
#[derive(Clone, Debug)]
pub struct Param {
    pub name: String,
    /// None for a required one.
    pub fallback: Option<Value>,
}

#[derive(Debug)]
pub struct Function {
    pub params: Vec<Param>,
    run: Run,
}

type Plain = fn(&Ground<'_>, &[Value]) -> R<Value>;
#[derive(Debug)]
enum Run {
    Plain(Plain),
    /// Takes texts only, whose lengths it charges.
    Texts(fn(&Ground<'_>, &[&str]) -> R<Value>),
    /// Can decide whether a try runs again.
    Decides(fn(&Value) -> bool),
    /// Writes outside of the execution.
    Writes(Plain),
    /// Returns when the thread goes on.
    Waits(fn(&Ground<'_>, &[Value]) -> R<i128>),
}

impl Function {
    /// It waits or writes, so only a call step can call it.
    pub fn blocks(&self) -> bool {
        matches!(self.run, Run::Writes(_) | Run::Waits(_))
    }
    pub fn is_predicate(&self) -> bool {
        matches!(self.run, Run::Decides(_))
    }
    /// The time until which it waits, if it does.
    pub fn until(&self, ground: &Ground<'_>, args: &[Value]) -> R<Option<i128>> {
        match &self.run {
            Run::Waits(run) => run(ground, args).map(Some),
            _ => Ok(None),
        }
    }
    /// Computes its value. Only until has an effect of one that waits.
    pub fn call(&self, ground: &Ground<'_>, args: &[Value]) -> R<Value> {
        match &self.run {
            Run::Plain(run) | Run::Writes(run) => run(ground, args),
            Run::Texts(run) => {
                let mut texts = Vec::with_capacity(args.len());
                let mut size = NODE;
                for (i, v) in args.iter().enumerate() {
                    let Value::Text(text) = v else {
                        return type_error(format!(
                            "The argument {} must be a string; got: {}",
                            i + 1,
                            v.kind()
                        ));
                    };
                    size += 4 * text.len();
                    texts.push(text.as_ref());
                }
                ground.charge(size)?;
                run(ground, &texts)
            }
            Run::Decides(retry) => {
                let retry = retry(&args[0]);
                ground.charge(2 * args[0].size())?;
                Ok(Value::Bool(retry))
            }
            Run::Waits(run) => run(ground, args).map(|_| Value::Null),
        }
    }
}

/// Finds a function by its name.
pub fn find(name: &str) -> Option<&'static Function> {
    static KNOWN: OnceLock<BTreeMap<&str, Function>> = OnceLock::new();
    let all = || {
        let modules = [data::ALL, numbers::ALL, text::ALL, times::ALL, ALL];
        let each = modules.into_iter().flatten();
        each.map(|(name, params, run)| {
            let mut names = params.split(' ').filter(|name| !name.is_empty());
            let mut list = Vec::new();
            // The ones after a ? are optional.
            let required = names.by_ref().take_while(|name| *name != "?");
            list.extend(required.map(|name| (name, None)));
            list.extend(names.map(|name| (name, Some(Value::Null))));
            let params = list.into_iter().map(|(name, fallback)| Param {
                name: name.into(),
                fallback,
            });
            let params = params.collect();
            let run = match run {
                Run::Plain(run) => Run::Plain(*run),
                Run::Texts(run) => Run::Texts(*run),
                Run::Decides(run) => Run::Decides(*run),
                Run::Writes(run) => Run::Writes(*run),
                Run::Waits(run) => Run::Waits(*run),
            };
            (*name, Function { params, run })
        })
        .collect()
    };
    KNOWN.get_or_init(all).get(name)
}

type Defined = (&'static str, &'static str, Run);

const ALL: &[Defined] = &[
    (
        "default",
        "val defaultVal",
        Run::Plain(|_, a| Ok(a[usize::from(a[0].is_null())].clone())),
    ),
    (
        "if",
        "condition ifTrue ifFalse",
        Run::Plain(|_, a| match &a[0] {
            Value::Bool(true) => Ok(a[1].clone()),
            Value::Bool(false) | Value::Null => Ok(a[2].clone()),
            v => type_error(format!(
                "The condition of 'if' must be a boolean; got: {}",
                v.kind()
            )),
        }),
    ),
    (
        "get_type",
        "arg",
        Run::Plain(|_, a| Ok(Value::text(a[0].kind()))),
    ),
    ("retry.always", "exception", Run::Decides(|_| true)),
    ("retry.never", "exception", Run::Decides(|_| false)),
    (
        "http.default_retry_predicate",
        "exception",
        Run::Decides(|v| {
            let tags = ["ConnectionError", "ConnectionFailedError", "TimeoutError"];
            transient(v, &[429, 502, 503, 504], &tags)
        }),
    ),
    (
        "http.default_retry_predicate_non_idempotent",
        "exception",
        Run::Decides(|v| transient(v, &[429, 503], &["ConnectionFailedError"])),
    ),
    (
        "sys.get_env",
        "name ? default",
        Run::Plain(|ground, a| {
            let (Value::Text(name), Value::Text(_) | Value::Null) = (&a[0], &a[1]) else {
                return type_error(format!(
                    "sys.get_env takes strings; got: {} and {}",
                    a[0].kind(),
                    a[1].kind()
                ));
            };
            if let Some(v) = ground.environment.get(name.as_ref()) {
                return Ok(Value::text(v));
            }
            ground.charge(name.len())?;
            Ok(a[1].clone())
        }),
    ),
    (
        "uuid.generate",
        "",
        Run::Plain(|ground, _| {
            let id = ground.uuid();
            ground.charge(40 * NODE)?;
            Ok(Value::text(&id))
        }),
    ),
];

/// Whether an error has one of the HTTP codes or tags.
fn transient(v: &Value, codes: &[i64], tags: &[&str]) -> bool {
    let Value::Map(map) = v else {
        return false;
    };
    let Map { members, .. } = map.as_ref();
    let tag = |v: &Value| matches!(v, Value::Text(tag) if tags.contains(&tag.as_ref()));
    matches!(members.get("code"), Some(Value::Int(code)) if codes.contains(code))
        || matches!(members.get("tags"), Some(Value::List(list)) if {
            let List { items, .. } = list.as_ref();
            items.iter().any(tag)
        })
}
