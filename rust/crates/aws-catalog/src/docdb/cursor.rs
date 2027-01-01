use super::{B, Doc, Error, Fields, Result, Tx};
use std::collections::{HashMap, VecDeque};
pub(super) const MAX_REPLY: usize = 3 << 20;
#[derive(Debug)]
pub(super) struct Cursor {
    owner: i64,
    port: String,
    principal: String,
    ns: String,
    left: VecDeque<Vec<u8>>,
    used: i64,
}
impl Cursor {
    fn active(&self, now: i64) -> bool {
        now.saturating_sub(self.used) <= 600_000
    }
    fn take(&self, n: i64) -> Vec<B> {
        let mut size = 0;
        self.left
            .iter()
            .take(usize::try_from(n).unwrap_or(usize::MAX))
            .take_while(|v| {
                size += v.len() + 16;
                size <= MAX_REPLY
            })
            .map(|v| B::Raw(v.clone()))
            .collect()
    }
}
#[derive(Debug, Default)]
pub struct Cursors(HashMap<i64, Cursor>);
#[derive(Default)]
pub(super) enum After {
    #[default]
    Nothing,
    Open(i64, Cursor),
    Read(i64, usize),
    Kill(Vec<i64>),
    Drop(String, String),
}
fn response(key: &str, batch: Vec<B>, id: i64, ns: String) -> Doc {
    vec![(
        "cursor".into(),
        B::Doc(vec![
            (key.into(), B::Array(batch)),
            ("id".into(), B::Long(id)),
            ("ns".into(), B::String(ns)),
        ]),
    )]
}
impl Tx<'_> {
    pub(super) fn finish(&mut self) {
        let map = &mut self.cursors.0;
        match std::mem::take(&mut self.after) {
            After::Nothing => (),
            After::Open(id, c) => {
                map.insert(id, c);
            }
            After::Read(id, n) => {
                if let Some(c) = map.get_mut(&id) {
                    c.used = self.now;
                    c.left.drain(..n);
                    if c.left.is_empty() {
                        map.remove(&id);
                    } else if c.left.capacity() > 2 * c.left.len() {
                        c.left.shrink_to_fit()
                    }
                }
            }
            After::Kill(ids) => {
                for id in ids {
                    map.remove(&id);
                }
            }
            After::Drop(ns, prefix) => map.retain(|_, c| {
                c.owner != self.owner
                    || !(c.ns == ns || !prefix.is_empty() && c.ns.starts_with(&prefix))
            }),
        }
    }
    pub(super) fn dropped(&mut self, ns: &str, prefix: &str) {
        self.after = After::Drop(ns.into(), prefix.into())
    }
    pub(super) fn cursor(
        &mut self,
        ns: String,
        documents: Vec<Vec<u8>>,
        batch: i64,
        single: bool,
    ) -> Result<Doc> {
        let mut c = Cursor {
            owner: self.owner,
            port: self.port.into(),
            principal: self.principal.into(),
            ns: ns.clone(),
            left: documents.into(),
            used: self.now,
        };
        let first = c.take(batch);
        c.left.drain(..first.len());
        let mut id = 0;
        if !c.left.is_empty() && !single {
            let map = &mut self.cursors.0;
            map.retain(|_, held| held.active(self.now) && (self.served)(&held.port));
            let bytes: usize = map
                .values()
                .chain(std::iter::once(&c))
                .flat_map(|x| x.left.iter())
                .map(|v| v.len() + 64)
                .sum();
            if map.values().filter(|x| x.owner == self.owner).count() >= 30 || bytes > 32 << 20 {
                return Err(Error(39,"The simulator keeps at most 30 cursors of a cluster, and 32 MB in all. Read or close one first.".into()));
            }
            c.left.shrink_to_fit();
            for v in &mut c.left {
                v.shrink_to_fit()
            }
            let mut buf = [0; 8];
            self.random(&mut buf)?;
            id = ((u64::from_le_bytes(buf) >> 1) | 1) as i64;
            if self.cursors.0.contains_key(&id) {
                return Err(Error::internal());
            }
            self.after = After::Open(id, c);
        }
        Ok(response("firstBatch", first, id, ns))
    }
    fn open(&self, id: i64) -> Option<&Cursor> {
        self.cursors.0.get(&id).filter(|c| {
            c.owner == self.owner && c.principal == self.principal && c.active(self.now)
        })
    }
    pub(super) fn get_more(&mut self, f: &mut Fields) -> Result<Doc> {
        let id = match f.any("getMore") {
            B::Long(n) => *n,
            B::None => 0,
            _ => {
                f.fail("getMore");
                0
            }
        };
        f.required("collection");
        let ns = format!("{}.{}", self.db, f.string("collection"));
        let batch = f.number("batchSize", 0);
        f.done()?;
        let c = self
            .open(id)
            .filter(|c| c.ns == ns)
            .ok_or_else(|| Error(43, format!("cursor id {id} not found")))?;
        let next = c.take(if batch == 0 { i64::MAX } else { batch });
        let open = if next.len() == c.left.len() { 0 } else { id };
        self.after = After::Read(id, next.len());
        Ok(response("nextBatch", next, open, ns))
    }
    pub(super) fn kill(&mut self, f: &mut Fields) -> Result<Doc> {
        f.string("killCursors");
        f.required("cursors");
        let mut killed = vec![];
        let mut missing = vec![];
        for id in f.array("cursors") {
            if let B::Long(n) = id
                && self.open(*n).is_some()
                && !killed.contains(n)
            {
                killed.push(*n)
            } else {
                missing.push(id.clone())
            }
        }
        let closed = killed.iter().copied().map(B::Long).collect();
        self.after = After::Kill(killed);
        Ok(vec![
            ("cursorsKilled".into(), B::Array(closed)),
            ("cursorsNotFound".into(), B::Array(missing)),
            ("cursorsAlive".into(), B::Array(vec![])),
            ("cursorsUnknown".into(), B::Array(vec![])),
        ])
    }
}
