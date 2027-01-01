//! FHIR search over the documented subset of resource types and parameters.
use super::{
    Refusal, invalid,
    moment::{Moment, moment},
    resource::{is_id, text},
};
use http::StatusCode;
use tenka_sim_aws_catalog::{form::Form, raw::Raw};
use tenka_sim_rules::policy::lower;

const PAGE: usize = 100;

#[derive(Clone, Copy, PartialEq)]
enum Compare {
    Code,
    Token,
    Text,
    Reference,
    Date,
}

/// How the values of a parameter compare and the elements that its R4
/// expression selects.
#[derive(Clone, Copy)]
struct Parameter {
    compare: Compare,
    paths: &'static [&'static str],
    /// The resource type to which the expression limits a reference, as in
    /// `subject.where(resolve() is Patient)`.
    target: &'static str,
}
const fn by(compare: Compare, paths: &'static [&'static str]) -> Parameter {
    Parameter {
        compare,
        paths,
        target: "",
    }
}
const IDENTIFIER: Parameter = by(Compare::Token, &["identifier"]);
const CATEGORY: Parameter = by(Compare::Token, &["category"]);
const CODE: Parameter = by(Compare::Token, &["code"]);
const STATUS: Parameter = by(Compare::Code, &["status"]);
const SUBJECT: Parameter = by(Compare::Reference, &["subject"]);
const ENCOUNTER: Parameter = by(Compare::Reference, &["encounter"]);
const PATIENT: Parameter = Parameter {
    target: "Patient",
    ..SUBJECT
};

type Parameters = &'static [(&'static str, Parameter)];
/// The served resource types with their parameters, both by name.
const TYPES: &[(&str, Parameters)] = &[
    (
        "Condition",
        &[
            ("category", CATEGORY),
            ("clinical-status", by(Compare::Token, &["clinicalStatus"])),
            ("code", CODE),
            ("encounter", ENCOUNTER),
            ("identifier", IDENTIFIER),
            (
                "onset-date",
                by(Compare::Date, &["onsetDateTime", "onsetPeriod"]),
            ),
            ("patient", PATIENT),
            ("recorded-date", by(Compare::Date, &["recordedDate"])),
            ("subject", SUBJECT),
        ],
    ),
    (
        "Encounter",
        &[
            ("class", by(Compare::Token, &["class"])),
            ("date", by(Compare::Date, &["period"])),
            ("identifier", IDENTIFIER),
            ("patient", PATIENT),
            ("status", STATUS),
            ("subject", SUBJECT),
        ],
    ),
    (
        "Observation",
        &[
            ("category", CATEGORY),
            ("code", CODE),
            (
                "date",
                by(
                    Compare::Date,
                    &["effectiveDateTime", "effectiveInstant", "effectivePeriod"],
                ),
            ),
            ("encounter", ENCOUNTER),
            ("identifier", IDENTIFIER),
            ("patient", PATIENT),
            ("status", STATUS),
            ("subject", SUBJECT),
        ],
    ),
    (
        "Patient",
        &[
            ("active", by(Compare::Code, &["active"])),
            ("birthdate", by(Compare::Date, &["birthDate"])),
            ("family", by(Compare::Text, &["name.family"])),
            ("gender", by(Compare::Code, &["gender"])),
            ("given", by(Compare::Text, &["name.given"])),
            ("identifier", IDENTIFIER),
            ("name", by(Compare::Text, &["name"])),
        ],
    ),
];
const COMMON: Parameters = &[
    ("_id", by(Compare::Code, &["id"])),
    ("_lastUpdated", by(Compare::Date, &["meta.lastUpdated"])),
];

/// The served resource types, by name.
pub fn types() -> impl Iterator<Item = &'static str> {
    TYPES.iter().map(|(kind, _)| *kind)
}
pub fn served(kind: &str) -> Option<&'static str> {
    types().find(|served| *served == kind)
}
pub fn names() -> String {
    types().collect::<Vec<_>>().join(", ")
}

/// One comparison of a search value with an element.
enum Test {
    /// The element is there, and it names this resource type if there is one.
    Present(&'static str),
    Code(String),
    Token {
        system: Option<String>,
        code: String,
    },
    Exact(String),
    Contains(String),
    Starts(String),
    Reference {
        kind: Option<String>,
        id: String,
        target: &'static str,
    },
    Date(String, Moment),
}

/// Selects the resources with an element that passes one of its tests. The
/// negated one selects the resources without such an element.
struct Criterion {
    paths: &'static [&'static str],
    tests: Vec<Test>,
    negated: bool,
}

/// The values at a path, looking into every list.
fn elements<'a>(value: &'a Raw, path: &str, out: &mut Vec<&'a Raw>) {
    match value {
        Raw::Array(items) => items.iter().for_each(|item| elements(item, path, out)),
        _ if path.is_empty() => out.push(value),
        Raw::Object(fields) => {
            let (name, rest) = path.split_once('.').unwrap_or((path, ""));
            if let Some(next) = fields.get(name) {
                elements(next, rest, out);
            }
        }
        _ => {}
    }
}
fn at<'a>(value: &'a Raw, path: &str) -> Vec<&'a Raw> {
    let mut out = Vec::new();
    elements(value, path, &mut out);
    out
}

impl Criterion {
    fn matches(&self, resource: &Raw) -> bool {
        let found = self.paths.iter().any(|path| {
            at(resource, path)
                .into_iter()
                .any(|element| self.tests.iter().any(|test| test.passes(element)))
        });
        found != self.negated
    }
}

fn member<'a>(value: &'a Raw, name: &str) -> &'a str {
    match value {
        Raw::Object(fields) => text(fields.get(name)),
        _ => "",
    }
}

fn is_type(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name.as_bytes()[0].is_ascii_uppercase()
        && name.bytes().all(|b| b.is_ascii_alphabetic())
}
/// The type, if there is one, and the id of a relative reference.
fn relative(reference: &str) -> Option<(Option<&str>, &str)> {
    let (kind, id) = match reference.split_once('/') {
        Some((kind, id)) => (Some(kind), id),
        None => (None, reference),
    };
    (is_id(id) && kind.is_none_or(is_type)).then_some((kind, id))
}
/// The reference of an element without the version that it names.
fn current(element: &Raw) -> &str {
    let reference = member(element, "reference");
    reference
        .split_once("/_history/")
        .map_or(reference, |(current, _)| current)
}
/// The resource type that a stored reference names: in its URL, relative or
/// absolute, or else as its type.
fn target(element: &Raw) -> &str {
    let named = current(element).rsplit_once('/').and_then(|(head, id)| {
        let kind = head.rsplit_once('/').map_or(head, |(_, kind)| kind);
        (is_id(id) && is_type(kind)).then_some(kind)
    });
    named.unwrap_or_else(|| member(element, "type"))
}

/// The time that a stored date or Period element covers. A nil end is open.
fn span(element: &Raw) -> Option<(Option<i128>, Option<i128>)> {
    if !matches!(element, Raw::Object(_)) {
        let at = moment(text(Some(element)))?;
        return Some((Some(at.from), Some(at.until)));
    }
    let start = moment(member(element, "start"));
    let end = moment(member(element, "end"));
    (start.is_some() || end.is_some()).then_some((start.map(|at| at.from), end.map(|at| at.until)))
}

impl Test {
    fn passes(&self, element: &Raw) -> bool {
        match self {
            Self::Present(kind) => kind.is_empty() || target(element) == *kind,
            Self::Code(code) => match element {
                Raw::Bool(flag) => flag.to_string() == *code,
                Raw::String(text) => text == code,
                _ => false,
            },
            Self::Token { system, code } => {
                let one = |element: &Raw| {
                    let value = match member(element, "code") {
                        "" => member(element, "value"),
                        value => value,
                    };
                    (code.is_empty() || value == code)
                        && system
                            .as_ref()
                            .is_none_or(|system| member(element, "system") == system)
                };
                // A CodeableConcept matches by its codings, a Coding or an
                // Identifier itself.
                let codings = match element {
                    Raw::Object(fields) => match fields.get("coding") {
                        Some(Raw::Array(codings)) => codings.as_slice(),
                        _ => &[],
                    },
                    _ => &[],
                };
                one(element) || codings.iter().any(one)
            }
            Self::Exact(want) => any_part(element, |value| value == want),
            Self::Contains(want) => any_part(element, |value| lower(value).contains(want)),
            Self::Starts(want) => any_part(element, |value| lower(value).starts_with(want)),
            Self::Reference { kind, id, target } => match relative(current(element)) {
                Some((Some(named), have)) => {
                    have == id
                        && kind.as_ref().is_none_or(|kind| kind == named)
                        && (target.is_empty() || named == *target)
                }
                _ => false,
            },
            Self::Date(prefix, want) => {
                span(element).is_some_and(|have| compares(prefix, want, have))
            }
        }
    }
}

/// A HumanName matches by any of its string parts.
fn any_part(element: &Raw, one: impl Fn(&str) -> bool) -> bool {
    one(text(Some(element)))
        || ["family", "given", "text", "prefix", "suffix"]
            .iter()
            .filter_map(|part| match element {
                Raw::Object(fields) => fields.get(*part),
                _ => None,
            })
            .flat_map(|part| at(part, ""))
            .any(|part| one(text(Some(part))))
}

/// Periods compare as the prefixes of FHIR R4 define.
fn compares(prefix: &str, want: &Moment, (from, until): (Option<i128>, Option<i128>)) -> bool {
    let within = from.is_some_and(|from| from >= want.from)
        && until.is_some_and(|until| until <= want.until);
    let later = until.is_none_or(|until| until > want.until);
    let earlier = from.is_none_or(|from| from < want.from);
    match prefix {
        "ne" => !within,
        "gt" => later,
        "lt" => earlier,
        "ge" => later || within,
        "le" => earlier || within,
        "sa" => from.is_some_and(|from| from >= want.until),
        "eb" => until.is_some_and(|until| until <= want.from),
        _ => within,
    }
}

impl Parameter {
    fn modifiers(&self) -> &'static [&'static str] {
        match self.compare {
            Compare::Text => &["exact", "contains"],
            Compare::Token | Compare::Code => &["not"],
            Compare::Reference | Compare::Date => &[],
        }
    }

    fn test(&self, name: &str, modifier: &str, value: &str) -> Result<Test, Refusal> {
        let refuse = |reason: &str| Err(invalid("value", format!("{name} {reason}")));
        if value.is_empty() || value.contains('\\') {
            return refuse(
                "has an empty value or a backslash escape, which the simulator does not support.",
            );
        }
        Ok(match self.compare {
            // The element implies its code system, so a value cannot name one.
            Compare::Code if value.contains('|') => {
                return refuse("takes a value without a system.");
            }
            Compare::Code => Test::Code(value.into()),
            Compare::Token => match value.split_once('|') {
                Some(("", "")) => return refuse("needs a system or a code."),
                Some((system, code)) => Test::Token {
                    system: Some(system.into()),
                    code: code.into(),
                },
                None => Test::Token {
                    system: None,
                    code: value.into(),
                },
            },
            Compare::Text => match modifier {
                "exact" => Test::Exact(value.into()),
                "contains" => Test::Contains(lower(value)),
                _ => Test::Starts(lower(value)),
            },
            Compare::Reference => match relative(value) {
                Some((kind, id)) => Test::Reference {
                    kind: kind.map(Into::into),
                    id: id.into(),
                    target: self.target,
                },
                None => return refuse("must be an id or Type/id."),
            },
            Compare::Date => {
                let prefixed = value.len() > 2 && value.as_bytes()[0] >= b'a';
                let (prefix, date) = if prefixed {
                    value.split_at_checked(2).unwrap_or_default()
                } else {
                    ("eq", value)
                };
                let known = ["eq", "ne", "gt", "lt", "ge", "le", "sa", "eb"].contains(&prefix);
                match moment(date).filter(|_| known) {
                    Some(want) => Test::Date(prefix.into(), want),
                    None => {
                        return refuse(
                            "must be a date with one of the prefixes eq, ne, gt, lt, ge, le, sa and eb.",
                        );
                    }
                }
            }
        })
    }
}

fn criterion(kind: &str, name: &str, value: &str) -> Result<Criterion, Refusal> {
    let (base, modifier) = match name.split_once(':') {
        Some((base, modifier)) => (base, Some(modifier)),
        None => (name, None),
    };
    let own = TYPES
        .iter()
        .find(|(served, _)| *served == kind)
        .map_or(&[][..], |(_, parameters)| parameters);
    let Some((_, parameter)) = own.iter().chain(COMMON).find(|(name, _)| *name == base) else {
        let names = own.iter().map(|(name, _)| *name).collect::<Vec<_>>();
        return Err(invalid(
            "not-supported",
            format!(
                "The simulator does not support search parameter {base} of {kind}; it supports _id, _lastUpdated, _count, _total, _format, {}.",
                names.join(", ")
            ),
        ));
    };
    let mut criterion = Criterion {
        paths: parameter.paths,
        tests: Vec::new(),
        negated: modifier == Some("not"),
    };
    if modifier == Some("missing") {
        criterion.negated = match value {
            "true" => true,
            "false" => false,
            _ => return Err(invalid("value", format!("{name} must be true or false."))),
        };
        criterion.tests.push(Test::Present(parameter.target));
        return Ok(criterion);
    }
    if let Some(modifier) = modifier
        && !parameter.modifiers().contains(&modifier)
    {
        return Err(invalid(
            "not-supported",
            format!("The simulator does not support modifier :{modifier} on {base}."),
        ));
    }
    // Comma-separated values are alternatives; repeated parameters all apply.
    for value in value.split(',') {
        let test = parameter.test(name, modifier.unwrap_or_default(), value)?;
        criterion.tests.push(test);
    }
    Ok(criterion)
}

pub fn format(value: &[u8]) -> Result<(), Refusal> {
    if matches!(
        value,
        b"json" | b"application/json" | b"application/fhir+json"
    ) {
        return Ok(());
    }
    Err(Refusal::new(
        StatusCode::NOT_ACCEPTABLE,
        "not-supported",
        "_format must be json: the simulator serves no other format.",
    ))
}

/// One parsed search request.
pub struct Search<'a> {
    pub parameters: &'a Form,
    criteria: Vec<Criterion>,
    /// The entries of one page.
    pub count: usize,
    /// Whether the answer counts every match.
    pub accurate: bool,
    /// The last id of the page before.
    pub after: String,
}

impl<'a> Search<'a> {
    pub fn parse(kind: &str, parameters: &'a Form) -> Result<Self, Refusal> {
        let mut search = Self {
            parameters,
            criteria: Vec::new(),
            count: PAGE,
            accurate: false,
            after: String::new(),
        };
        for (name, values) in parameters {
            let name = String::from_utf8_lossy(name);
            let values = values
                .iter()
                .map(|value| String::from_utf8_lossy(value))
                .collect::<Vec<_>>();
            let once = matches!(&*name, "_count" | "_total" | "_format" | "page");
            if !once {
                for value in &values {
                    search.criteria.push(criterion(kind, &name, value)?);
                }
                continue;
            }
            let [value] = values.as_slice() else {
                return Err(invalid("value", format!("{name} may be given once.")));
            };
            match &*name {
                "_count" => {
                    search.count = Some(value)
                        .filter(|value| value.bytes().all(|b| b.is_ascii_digit()))
                        .and_then(|value| value.parse().ok())
                        .filter(|count| (1..=PAGE).contains(count) && value.len() <= 9)
                        .ok_or_else(|| {
                            invalid("value", format!("_count must be from 1 to {PAGE}."))
                        })?;
                }
                "_total" => {
                    search.accurate = match &**value {
                        "accurate" => true,
                        "none" => false,
                        _ => return Err(invalid("value", "_total must be accurate or none.")),
                    };
                }
                "_format" => format(value.as_bytes())?,
                _ if is_id(value) => search.after = value.to_string(),
                _ => {
                    return Err(invalid(
                        "value",
                        "page must come from the next link of a search.",
                    ));
                }
            }
        }
        Ok(search)
    }

    pub fn selects(&self, resource: &Raw) -> bool {
        self.criteria.iter().all(|c| c.matches(resource))
    }
}
