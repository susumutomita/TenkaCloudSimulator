//! Lists of stored resources.
use super::{Answer, Result, call::Call, fail, query_refused, store, value::text};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tenka_sim_rules::{azure::SUBSCRIPTION, policy::lower};

#[derive(Deserialize, Serialize)]
struct Position {
    s: String,
    t: String,
    a: i64,
}

/// The token of a page, bound to its list.
pub(super) fn token(scope: &str, kind: &str, after: i64) -> String {
    let position = Position {
        s: scope.into(),
        t: kind.into(),
        a: after,
    };
    URL_SAFE_NO_PAD.encode(serde_json::to_string(&position).expect("a page token"))
}

pub(super) fn bad_token() -> super::Failure {
    fail(
        400,
        "InvalidSkipToken",
        "The $skiptoken is invalid for this list operation.",
    )
}

impl Call<'_> {
    /// Where the page of a list starts.
    pub fn position(&self, scope: &str, kind: &str) -> Result<i64> {
        if self.token.is_empty() {
            return Ok(0);
        }
        URL_SAFE_NO_PAD
            .decode(&self.token)
            .ok()
            .and_then(|bytes| serde_json::from_slice::<Position>(&bytes).ok())
            .filter(|position| position.s == scope && position.t == kind)
            .map(|position| position.a)
            .ok_or_else(bad_token)
    }

    pub fn list(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let t = self.target();
        let (column, scope) = if t.group {
            ("parent", self.parent_key())
        } else if self.bound.group.is_empty() {
            ("subscription", SUBSCRIPTION.to_owned())
        } else {
            self.scope_exists(tx, self.names.len())?;
            ("parent", self.parent_key())
        };
        let kinds = if self.bound.whole {
            store::types(t.set())
        } else {
            store::types([t.key.as_str()])
        };
        let size = self.page_size()?;
        let place = format!("{column}:{scope}");
        let after = self.position(&place, &t.key)?;
        let mut rows = store::rows(
            tx,
            &format!(
                "{column}=? AND type IN (SELECT value FROM json_each(?)) AND seq>? ORDER BY seq"
            ),
            params![scope, kinds, after],
        )?;
        if let Some(Value::String(suffix)) = self.params.get("$recordsetnamesuffix") {
            let end = lower(&format!(".{suffix}"));
            rows.retain(|row| lower(text(&row.document, "name")).ends_with(&end));
        }
        if let Some(skip) = self.params.get("$skip").and_then(Value::as_i64) {
            rows.drain(..usize::try_from(skip).unwrap_or(0).min(rows.len()));
        }
        let pageable = self
            .bound
            .op
            .pageable
            .as_ref()
            .ok_or_else(super::internal)?;
        let more = rows.len() > size && !pageable.next_link_name.is_empty();
        if more {
            rows.truncate(size);
        }
        let last = rows.last().map_or(after, |row| row.seq);
        let items = rows
            .into_iter()
            .map(|row| self.observed(tx, row.document))
            .collect::<Result<Vec<_>>>()?;
        let mut out = json!({});
        out[&pageable.item_name] = json!(items);
        if more {
            out[&pageable.next_link_name] = json!(self.next_link(&token(&place, &t.key, last)));
        }
        Ok((200, Some(out)))
    }
}

/// The page size of a list that takes it as a text.
pub(super) fn written_size(parameter: &str, written: Option<&Value>) -> Result<usize> {
    let Some(text) = written.and_then(Value::as_str) else {
        return Ok(store::PAGE);
    };
    text.parse::<usize>()
        .ok()
        .filter(|n| *n > 0)
        .map(|n| n.min(store::LARGEST_PAGE))
        .ok_or_else(|| {
            query_refused(format!(
                "Query parameter '{parameter}' must be a positive number."
            ))
        })
}
