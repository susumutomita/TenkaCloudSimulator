//! Recovery snapshots for a single authority. Native listing shares the
//! cursor rules, but uses a different scope, table and timestamp encoding.
mod scope;
use super::*;
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use tenka_sim_rules::monitoring::form::timestamp;
#[cfg(test)]
mod tests;
const MAX: usize = 128;
const PAGE_BYTES: usize = 8 << 20;
const TTL: i64 = 600_000;

#[derive(Clone, Copy)]
pub struct Filter<'a> {
    pub invoked_after: &'a str,
    pub max_results: usize,
    pub next_token: &'a str,
}

#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Summary {
    pub command_id: String,
    pub request: Request,
    pub requested_at: i64,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Page {
    authority: Authority,
    invoked_after: i64,
    max_results: usize,
    expires_at: i64,
    commands: Vec<Summary>,
}

impl Filter<'_> {
    pub(super) fn after(self) -> Result<i64> {
        ensure!((1..=50).contains(&self.max_results), INVALID);
        let ns = timestamp(self.invoked_after)
            .filter(|n| *n >= 0)
            .context(INVALID)?;
        Ok(i64::try_from(ns / 1_000_000)?)
    }
    pub(super) fn cursor(self) -> Result<Option<(String, usize)>> {
        if self.next_token.is_empty() {
            return Ok(None);
        }
        let (token, text) = self.next_token.split_once('.').context(INVALID)?;
        let offset = text.parse::<usize>().ok().context(INVALID)?;
        ensure!(
            lease::hex(token) && (1..MAX).contains(&offset) && offset.to_string() == text,
            INVALID
        );
        Ok(Some((token.into(), offset)))
    }
    pub(super) fn slice(
        self,
        commands: Vec<Summary>,
        after: i64,
        token: String,
        offset: usize,
    ) -> Result<(Vec<Summary>, String)> {
        ensure!(
            commands.len() <= MAX
                && (offset == 0
                    || offset < commands.len() && offset.is_multiple_of(self.max_results)),
            INVALID
        );
        for item in &commands {
            ensure!(
                record::valid_id(&item.command_id)
                    && item.request.valid()
                    && item.requested_at >= after,
                INVALID
            );
        }
        ensure!(
            commands
                .windows(2)
                .all(|w| (w[0].requested_at, &w[0].command_id)
                    < (w[1].requested_at, &w[1].command_id)),
            INVALID
        );
        let end = offset + self.max_results;
        let next = if end < commands.len() {
            format!("{token}.{end}")
        } else {
            String::new()
        };
        Ok((
            commands
                .into_iter()
                .skip(offset)
                .take(self.max_results)
                .collect(),
            next,
        ))
    }
}

pub(super) fn expiry(now: i64) -> Result<i64> {
    now.checked_add(TTL).context(INVALID)
}

#[derive(Clone, Copy)]
pub(super) enum Pages {
    Recovery,
    Native,
}
impl Pages {
    fn table(self) -> &'static str {
        match self {
            Self::Recovery => "aws_ssm_command_pages",
            Self::Native => "aws_ssm_native_command_pages",
        }
    }
    pub(super) fn load<P: DeserializeOwned + Serialize>(
        self,
        tx: &Transaction<'_>,
        token: &str,
    ) -> Result<P> {
        let raw = tx
            .query_row(
                &format!("SELECT record FROM {} WHERE token=?", self.table()),
                [token],
                |r| {
                    Ok(r.get_ref(0)?
                        .as_str()
                        .ok()
                        .filter(|s| s.len() <= PAGE_BYTES)
                        .map(str::to_owned))
                },
            )?
            .context(INVALID)?;
        let page: P = serde_json::from_str(&raw).ok().context(INVALID)?;
        ensure!(lease::canonical(&page)? == raw, INVALID);
        Ok(page)
    }
    pub(super) fn save(
        self,
        tx: &Transaction<'_>,
        now: i64,
        host: &dyn Host,
        page: &impl Serialize,
    ) -> Result<String> {
        let raw = lease::canonical(page)?;
        ensure!(raw.len() <= PAGE_BYTES, INVALID);
        let table = self.table();
        let expires = match self {
            Self::Recovery => "ExpiresAt",
            Self::Native => "Expires",
        };
        tx.execute(
            &format!("DELETE FROM {table} WHERE json_extract(record,'$.{expires}')<=?"),
            [now],
        )?;
        let token = id::random_hex::<32>(host).map_err(anyhow::Error::msg)?;
        let changed=tx.execute(&format!("INSERT INTO {table}(token,record) SELECT ?,? WHERE (SELECT count(*) FROM {table})<16"),params![token,raw])?;
        ensure!(changed == 1, INVALID);
        let verified: String = tx.query_row(
            &format!("SELECT record FROM {table} WHERE token=?"),
            [&token],
            |r| r.get(0),
        )?;
        ensure!(verified == raw, INVALID);
        Ok(token)
    }
}

// Always enforce the global row bound. Full canonical validation and the
// token-index read happen only for records belonging to this caller.
pub(super) fn scoped(
    tx: &Transaction<'_>,
    matches: impl Fn(&Authority) -> bool,
) -> Result<Vec<(String, Authority)>> {
    let mut stmt = tx.prepare("SELECT id,record FROM aws_ssm_commands ORDER BY id LIMIT 129")?;
    let mut rows = stmt.query([])?;
    let mut keys = Vec::new();
    let mut count = 0;
    while let Some(row) = rows.next()? {
        count += 1;
        ensure!(count <= MAX, INVALID);
        let id: String = row.get(0)?;
        let raw = bounded(row, 1)?.context(INVALID)?;
        let authority = scope::extract(&raw)?;
        if matches(&authority) {
            keys.push((id, authority));
        }
    }
    Ok(keys)
}

pub(super) fn summaries(
    keys: Vec<(String, Authority)>,
    after: i64,
    mut read: impl FnMut(&str, &Authority) -> Result<Command>,
) -> Result<Vec<Summary>> {
    let mut out = Vec::new();
    for (id, a) in keys {
        let c = read(&id, &a)?;
        if c.requested_at >= after {
            out.push(Summary {
                command_id: c.command_id,
                request: c.request,
                requested_at: c.requested_at,
            });
        }
    }
    out.sort_by(|l, r| (l.requested_at, &l.command_id).cmp(&(r.requested_at, &r.command_id)));
    Ok(out)
}

impl<B: DurableBackend> Store<B>
where
    B::Error: Into<anyhow::Error>,
{
    pub fn list(
        &self,
        ctx: &Context,
        host: &dyn Host,
        a: &Authority,
        f: Filter<'_>,
    ) -> Result<(Vec<Summary>, String)> {
        ensure!(a.valid(), INVALID);
        let after = f.after()?;
        self.transaction(ctx, &mut false, |tx| {
            let now = host.unix_millis();
            let end = expiry(now)?;
            let (commands, token, offset) = if let Some((key, offset)) = f.cursor()? {
                let page: Page = Pages::Recovery.load(tx, &key)?;
                ensure!(
                    page.authority == *a
                        && page.invoked_after == after
                        && page.max_results == f.max_results
                        && page.expires_at > now
                        && page.expires_at <= end,
                    INVALID
                );
                (page.commands, key, offset)
            } else {
                let keys = scoped(tx, |candidate| candidate == a)?;
                let commands = summaries(keys, after, |id, a| Ok(read(tx, a, id)?.0))?;
                let page = Page {
                    authority: a.clone(),
                    invoked_after: after,
                    max_results: f.max_results,
                    expires_at: end,
                    commands,
                };
                let token = if page.commands.len() > f.max_results {
                    Pages::Recovery.save(tx, now, host, &page)?
                } else {
                    String::new()
                };
                (page.commands, token, 0)
            };
            f.slice(commands, after, token, offset)
        })
    }
}
