//! Pages of the lists that hold resources or operations by sequence number.
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use serde_json::Value;

const DEFAULT: i64 = 50;
const MOST: i64 = 1000;

#[derive(Serialize, Deserialize)]
struct Cursor<'a> {
    #[serde(borrow)]
    p: std::borrow::Cow<'a, str>,
    #[serde(borrow)]
    k: std::borrow::Cow<'a, str>,
    a: i64,
}

/// The part of the list of `kind` below `parent` that a request asks for.
pub struct Page<'a> {
    parent: &'a str,
    kind: &'a str,
    pub size: i64,
    /// The sequence number of the last item of the page before.
    pub after: i64,
}

impl<'a> Page<'a> {
    pub fn new(
        parent: &'a str,
        kind: &'a str,
        size: Option<&str>,
        token: Option<&str>,
    ) -> Result<Self, &'static str> {
        let size = match size.map(str::parse::<i64>).transpose() {
            Ok(None | Some(0)) => DEFAULT,
            Ok(Some(size)) if size > 0 => size.min(MOST),
            _ => return Err("Invalid page size."),
        };
        let mut page = Self {
            parent,
            kind,
            size,
            after: 0,
        };
        if let Some(token) = token.filter(|token| !token.is_empty()) {
            page.after = page.read(token).ok_or("Invalid page token.")?;
        }
        Ok(page)
    }

    fn read(&self, token: &str) -> Option<i64> {
        let bytes = URL_SAFE_NO_PAD.decode(token).ok()?;
        let cursor: Cursor<'_> = serde_json::from_slice(&bytes).ok()?;
        (cursor.p == self.parent && cursor.k == self.kind && cursor.a >= 0).then_some(cursor.a)
    }

    /// Take the items from rows with their sequence numbers. The query reads
    /// one row more than the page has. The second value is the next page's
    /// token.
    pub fn take<E>(
        &self,
        rows: impl Iterator<Item = Result<(i64, Value), E>>,
    ) -> Result<(Vec<Value>, Option<String>), E> {
        let mut items = Vec::new();
        let mut last = self.after;
        for row in rows {
            let (seq, item) = row?;
            if items.len() as i64 == self.size {
                let cursor = Cursor {
                    p: self.parent.into(),
                    k: self.kind.into(),
                    a: last,
                };
                let token = serde_json::to_vec(&cursor).unwrap_or_default();
                return Ok((items, Some(URL_SAFE_NO_PAD.encode(token))));
            }
            last = seq;
            items.push(item);
        }
        Ok((items, None))
    }
}
