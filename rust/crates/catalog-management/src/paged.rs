//! Pages of a complete, ordered answer. The token is an offset that belongs to
//! the operation, the Region and the request.
use tenka_sim_aws_catalog::{
    attach::{Input, fault},
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::{
        fingerprint,
        page::{Keys, page_after, page_token},
    },
    value::{Canonical, Failure, project},
};

/// The members of a list request that do not say what it lists.
pub(crate) struct Cursor {
    keys: Keys,
    scope: String,
    /// The position of the token, if the request has one.
    pub after: Option<i64>,
    pub limit: usize,
}

impl Cursor {
    pub fn of(q: &Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Self> {
        Self::or(q, input, invalid)
    }

    /// The same for a service with a refusal of its own for a wrong token.
    pub fn or(q: &Lookup<'_, '_, '_, '_>, input: &Input, refusal: fn() -> Failure) -> Result<Self> {
        let model = q.call.service.model();
        let keys = Keys::bind(model, &model.operations[q.call.name]);
        let scope =
            fingerprint(input, &[&keys.input_token, &keys.limit_key]).map_err(Failure::from)?;
        let after = match input.get(&keys.input_token) {
            Some(Canonical::String(token)) if !token.is_empty() => {
                Some(page_after(token, q.call.name, &q.call.region, &scope).ok_or_else(refusal)?)
            }
            _ => None,
        };
        let limit = match input.get(&keys.limit_key) {
            Some(Canonical::Integer(limit)) if *limit > 0 => {
                usize::try_from(*limit).unwrap_or(usize::MAX)
            }
            _ => 100,
        };
        Ok(Self {
            keys,
            scope,
            after,
            limit,
        })
    }

    /// Say in the answer where the next page starts.
    pub fn next(&self, q: &Lookup<'_, '_, '_, '_>, out: &mut Fields, after: i64) {
        let token = page_token(q.call.name, &q.call.region, &self.scope, after);
        out.insert(self.keys.output_token.clone(), Raw::String(token));
    }
}

fn invalid() -> Failure {
    fault("token", "", "Invalid pagination token for this request.")
}

pub(crate) fn paged(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Input,
    mut items: Vec<Raw>,
    member: &str,
) -> Result<Fields> {
    let cursor = Cursor::of(q, input)?;
    let start = match cursor.after {
        Some(after) => usize::try_from(after)
            .ok()
            .filter(|start| *start <= items.len())
            .ok_or_else(invalid)?,
        None => 0,
    };
    let rest = items.split_off(start);
    let more = rest.len() > cursor.limit;
    let shown: Vec<Raw> = rest.into_iter().take(cursor.limit).collect();
    let mut out = Fields::new();
    if more {
        cursor.next(q, &mut out, (start + shown.len()) as i64);
    }
    out.insert(member.into(), Raw::Array(shown));
    Ok(out)
}

/// A stored document as an official shape shows it.
pub(crate) fn shown(q: &Lookup<'_, '_, '_, '_>, shape: &str, document: Fields) -> Raw {
    project(q.call.service.model(), shape, &Raw::Object(document), 0).unwrap_or(Raw::Null)
}

/// A stored document as the answer of the operation.
pub(crate) fn answer(q: &Lookup<'_, '_, '_, '_>, document: Fields) -> Fields {
    let operation = q.call.service.model().operations.get(q.call.name);
    let shape = operation.and_then(|operation| operation.output.as_deref());
    match shown(q, shape.unwrap_or_default(), document) {
        Raw::Object(fields) => fields,
        _ => Fields::new(),
    }
}
