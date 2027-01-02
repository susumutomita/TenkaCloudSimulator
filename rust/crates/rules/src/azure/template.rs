//! Declarations of deployment templates as values: types, members, loops,
//! resource IDs and the order of resources.
use super::{
    SUBSCRIPTION,
    expression::evaluate::{Budget, Data},
};
use crate::policy::{equal_fold, lower};
use alloc::{
    collections::{BTreeMap, BTreeSet},
    format,
    string::{String, ToString},
    sync::Arc,
    vec::Vec,
};

/// The type of a parameter, an output or a value of a function.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Kind {
    String,
    SecureString,
    Int,
    Bool,
    Object,
    SecureObject,
    Array,
}

impl Kind {
    const ALL: [(Self, &str); 7] = [
        (Self::String, "String"),
        (Self::SecureString, "SecureString"),
        (Self::Int, "Int"),
        (Self::Bool, "Bool"),
        (Self::Object, "Object"),
        (Self::SecureObject, "SecureObject"),
        (Self::Array, "Array"),
    ];

    /// The type that a declaration names.
    pub fn named(declared: &Data) -> Option<Self> {
        let Data::Text(text) = declared else {
            return None;
        };
        let text = lower(text);
        Self::ALL
            .iter()
            .find(|(_, name)| lower(name) == text)
            .map(|(kind, _)| *kind)
    }

    pub fn name(self) -> &'static str {
        Self::ALL
            .iter()
            .find(|(kind, _)| *kind == self)
            .map_or("", |(_, name)| name)
    }

    /// A value of the type is never returned or stored.
    pub fn secure(self) -> bool {
        matches!(self, Self::SecureString | Self::SecureObject)
    }

    pub fn accepts(self, value: &Data) -> bool {
        matches!(
            (self, value),
            (Self::String | Self::SecureString, Data::Text(_))
                | (Self::Int, Data::Integer(_))
                | (Self::Bool, Data::Boolean(_))
                | (Self::Object | Self::SecureObject, Data::Object(_))
                | (Self::Array, Data::Array(_))
        )
    }
}

/// The place an expression stands in. It decides the loops, the parameters
/// and the functions that the expression may use.
#[derive(Clone, Default)]
pub struct Site {
    /// The loop of `copyIndex` without a name.
    pub active: String,
    /// The index of each enclosing loop by its name in lower case.
    pub copies: BTreeMap<Arc<str>, i64>,
    /// The function `reference` is not allowed.
    pub fixed: bool,
    /// The default value of a parameter, where time and chance are allowed.
    pub default: bool,
    /// The parameters of a user-defined function.
    pub private: Option<Arc<BTreeMap<String, Data>>>,
}

impl Site {
    /// The same place inside one iteration of a loop.
    pub fn inside(&self, label: &str, index: usize) -> Self {
        let mut next = self.clone();
        next.copies.insert(lower(label).into(), index as i64);
        next
    }

    /// The same place without `reference`.
    pub fn fixed(&self) -> Self {
        Self {
            fixed: true,
            ..self.clone()
        }
    }
}

/// Refuse two members whose names differ only in case, because the language
/// would read either.
pub fn distinct(object: &BTreeMap<String, Data>, place: &str) -> Result<(), String> {
    let mut seen = BTreeSet::new();
    match object.keys().find(|name| !seen.insert(lower(name))) {
        Some(name) => Err(format!(
            "The {place} has the member '{name}' twice, in different case"
        )),
        None => Ok(()),
    }
}

/// Refuse a member that the language does not define in a place or that the
/// simulator does not support.
pub fn members(value: &Data, place: &str, allowed: &[&str]) -> Result<(), String> {
    let Data::Object(object) = value else {
        return Ok(());
    };
    distinct(object, place)?;
    match object
        .keys()
        .find(|name| !allowed.iter().any(|known| equal_fold(known, name)))
    {
        Some(name) => Err(format!(
            "The {place} has the member '{name}', which is unknown or not supported by the simulator"
        )),
        None => Ok(()),
    }
}

/// Four numbers of at most nine digits, such as `1.0.0.0`.
pub fn content_version(text: &str) -> bool {
    let mut count = 0;
    text.split('.').all(|part| {
        count += 1;
        (1..=9).contains(&part.len()) && part.bytes().all(|b| b.is_ascii_digit())
    }) && count == 4
}

/// The expression inside of a template text. Two opening brackets at the
/// start stand for a literal one.
pub fn expression(text: &str) -> Option<&str> {
    text.strip_prefix('[')
        .filter(|inner| !inner.starts_with('['))?
        .strip_suffix(']')
}

/// Refuse a value outside of the bounds of its declaration. An error tells
/// whether the declaration is wrong, or else the value.
pub fn bounded(declaration: &Data, value: &Data) -> Result<(), (bool, String)> {
    let number = match value {
        Data::Integer(n) => Some(*n),
        _ => None,
    };
    let size = match value {
        Data::Text(text) => Some(text.chars().count() as i64),
        Data::Array(items) => Some(items.len() as i64),
        _ => None,
    };
    for (member, actual, low) in [
        ("minValue", number, true),
        ("maxValue", number, false),
        ("minLength", size, true),
        ("maxLength", size, false),
    ] {
        let Some(limit) = declaration.member(member) else {
            continue;
        };
        let (Data::Integer(limit), Some(actual)) = (limit, actual) else {
            return Err((true, format!("has an invalid {member}")));
        };
        if low && actual < *limit || !low && actual > *limit {
            return Err((false, format!("The parameter violates {member} '{limit}'.")));
        }
    }
    Ok(())
}

/// The template without the values of secure parameters, which are never
/// stored.
pub fn public(template: &Data, declared: &BTreeMap<String, Data>) -> Data {
    let Data::Object(template) = template else {
        return Data::Null;
    };
    let shown = |declaration: &Data| match declaration {
        Data::Object(members)
            if Kind::named(own(declaration, "type")).is_some_and(Kind::secure) =>
        {
            let kept = members.iter().filter(|(name, _)| {
                !equal_fold(name, "defaultValue") && !equal_fold(name, "allowedValues")
            });
            Data::object(kept.map(|(k, v)| (k.clone(), v.clone())).collect())
        }
        _ => declaration.clone(),
    };
    let parameters = || {
        Data::object(
            declared
                .iter()
                .map(|(name, declaration)| (name.clone(), shown(declaration)))
                .collect(),
        )
    };
    Data::object(
        template
            .iter()
            .map(|(name, value)| {
                let kept = if equal_fold(name, "parameters") {
                    parameters()
                } else {
                    value.clone()
                };
                (name.clone(), kept)
            })
            .collect(),
    )
}

static NOTHING: Data = Data::Null;

/// The member with an exact name, null if there is none.
pub fn own<'a>(value: &'a Data, name: &str) -> &'a Data {
    match value {
        Data::Object(map) => map.get(name).unwrap_or(&NOTHING),
        _ => &NOTHING,
    }
}

/// The member with a name in any case, null if there is none.
pub fn member<'a>(value: &'a Data, name: &str) -> &'a Data {
    value.member(name).unwrap_or(&NOTHING)
}

/// The text of the template that stands for a value. Errors repeat it in
/// place of the value, because a value can hold a secret.
pub fn source(value: &Data) -> String {
    match value {
        Data::Text(text) if text.len() > 256 => {
            format!("{}...", &text[..text.floor_char_boundary(256)])
        }
        Data::Text(text) => text.to_string(),
        _ => "(not a string)".into(),
    }
}

pub fn argument<'a>(value: &'a Data, what: &str) -> Result<&'a str, String> {
    match value {
        Data::Text(text) => Ok(text),
        _ => Err(format!("The {what} must be a string.")),
    }
}

/// `<scope>/providers/<type>/<name>...` with the names between the segments
/// of the type. The text is paid for before it is built.
pub fn joined_id(b: &mut Budget<'_>, scope: &[&str], args: &[Data]) -> Result<Data, String> {
    let mut texts = Vec::with_capacity(args.len());
    for (i, arg) in args.iter().enumerate() {
        let what = if i == 0 {
            "resource type"
        } else {
            "resource name"
        };
        texts.push(argument(arg, what)?);
    }
    b.grow(texts.iter().chain(scope).map(|text| text.len()).sum())?;
    let (kind, names) = texts.split_first().unwrap_or((&"", &[]));
    let count = kind.matches('/').count();
    if count != names.len() || count == 0 {
        return Err(format!(
            "Unable to evaluate template language function 'resourceId': the type requires '{}' resource name argument(s). Please see https://aka.ms/arm-functions-resource#resourceid for usage details.",
            count.max(1)
        ));
    }
    let mut parts = kind.split('/');
    let mut id = scope.to_vec();
    id.push("providers");
    id.extend(parts.next());
    for (part, name) in parts.zip(names) {
        id.extend([part, name]);
    }
    Ok(Data::Text(id.join("/").into()))
}

/// `resourceId([subscription], [resource group], type, names...)`.
pub fn resource_id(b: &mut Budget<'_>, group: &str, args: &[Data]) -> Result<Data, String> {
    let typed = |arg: &Data| matches!(arg, Data::Text(text) if text.contains('/'));
    let most = args.len().saturating_sub(1).min(2);
    let lead = args[..most].iter().take_while(|arg| !typed(arg)).count();
    let mut scope = ["/subscriptions", SUBSCRIPTION, "resourceGroups", group];
    if lead == 2 {
        scope[1] = argument(&args[0], "subscription ID")?;
    }
    if lead > 0 {
        scope[3] = argument(&args[lead - 1], "resource group name")?;
    }
    joined_id(b, &scope, &args[lead..])
}

/// An order in which each entry follows those that it waits for, and that
/// keeps the given order otherwise. The error is the first entry of a cycle.
pub fn order(after: &[Vec<usize>]) -> Result<Vec<usize>, usize> {
    let mut waiting: Vec<usize> = after.iter().map(Vec::len).collect();
    let mut followers = alloc::vec![Vec::new(); after.len()];
    for (i, before) in after.iter().enumerate() {
        for &before in before {
            followers[before].push(i);
        }
    }
    let mut ready: BTreeSet<usize> = (0..after.len()).filter(|i| waiting[*i] == 0).collect();
    let mut out = Vec::with_capacity(after.len());
    while let Some(next) = ready.pop_first() {
        out.push(next);
        for &i in &followers[next] {
            waiting[i] -= 1;
            if waiting[i] == 0 {
                ready.insert(i);
            }
        }
    }
    match waiting.iter().position(|n| *n > 0) {
        Some(at) => Err(at),
        None => Ok(out),
    }
}

#[test]
fn order_keeps_the_template_and_finds_cycles() {
    let after = alloc::vec![alloc::vec![3], Vec::new(), alloc::vec![0, 1], Vec::new()];
    assert_eq!(order(&after), Ok(alloc::vec![1, 3, 0, 2]));
    let cycle = alloc::vec![Vec::new(), alloc::vec![2], alloc::vec![1]];
    assert_eq!(order(&cycle), Err(1));
}

#[test]
fn declarations_and_resource_ids() {
    let text = |text: &str| Data::Text(text.into());
    assert_eq!(Kind::named(&text("secureSTRING")), Some(Kind::SecureString));
    assert!(Kind::named(&Data::Null).is_none() && !Kind::Int.accepts(&Data::Decimal(1.0)));
    assert!(content_version("1.0.0.0") && !content_version("1.0.0") && !content_version("1..0.0"));
    assert_eq!(expression("[a]"), Some("a"));
    assert!(expression("[[a]").is_none() && expression("[").is_none());
    let limit = Data::object(BTreeMap::from([("MinLength".into(), Data::Integer(2))]));
    assert!(bounded(&limit, &text("雪雪")).is_ok());
    assert!(bounded(&limit, &text("雪")).is_err_and(|(declared, _)| !declared));
    assert!(bounded(&limit, &Data::Integer(5)).is_err_and(|(declared, _)| declared));
    let mut check = || Ok(());
    let mut b = Budget::new(100, 1000, &mut check);
    let end = "providers/A.B/c/x/d/y";
    for (args, scope) in [
        (["A.B/c/d", "x", "y"].as_slice(), [SUBSCRIPTION, "g"]),
        (&["other", "A.B/c/d", "x", "y"], [SUBSCRIPTION, "other"]),
        (&["s", "o", "A.B/c/d", "x", "y"], ["s", "o"]),
    ] {
        let args: Vec<Data> = args.iter().map(|arg| text(arg)).collect();
        let want = format!(
            "/subscriptions/{}/resourceGroups/{}/{end}",
            scope[0], scope[1]
        );
        assert_eq!(resource_id(&mut b, "g", &args), Ok(text(&want)));
    }
    assert!(resource_id(&mut b, "g", &[text("A.B/c"), text("x"), text("y")]).is_err());
}
