//! The native IAM view spans deployments of one stable local role. Recheck
//! every selected command against durable state, including resumed pages.
use super::{
    list::{Pages, expiry, scoped, summaries},
    *,
};
use serde::{Deserialize, Serialize};
use std::collections::BTreeSet;

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct NativePage {
    principal: String,
    region: String,
    invoked_after: String,
    max_results: usize,
    expires: i64,
    commands: Vec<Summary>,
}

fn matches(a: &Authority, principal: &str, region: &str) -> bool {
    a.account == lease::ACCOUNT && a.principal == principal && a.region == region
}

impl<B: DurableBackend> Store<B>
where
    B::Error: Into<anyhow::Error>,
{
    pub fn initialize_native(&self) -> Result<()> {
        self.db
            .lock()
            .map_err(|_| anyhow::anyhow!(INVALID))?
            .execute_batch(include_str!(
                "../../../../../../generated/schema/source-aws_ssm_native_command_pages.sql"
            ))?;
        Ok(())
    }
    pub fn retained_authority(
        &self,
        ctx: &Context,
        principal: &str,
        region: &str,
        id: &str,
    ) -> Result<Authority> {
        let authority = self.transaction(ctx, &mut false, |tx| {
            let raw = tx
                .query_row(
                    "SELECT record FROM aws_ssm_commands WHERE id=?",
                    [id],
                    |r| bounded(r, 0),
                )?
                .context(INVALID)?;
            let c: Command = serde_json::from_str(&raw).ok().context(INVALID)?;
            ensure!(
                c.command_id == id && matches(&c.authority, principal, region),
                INVALID
            );
            Ok(c.authority)
        })?;
        self.get(ctx, &authority, id)?;
        Ok(authority)
    }

    pub fn native_list(
        &self,
        ctx: &Context,
        host: &dyn Host,
        principal: &str,
        region: &str,
        f: Filter<'_>,
    ) -> Result<(Vec<Summary>, String)> {
        let now = host.unix_millis();
        let end = expiry(now)?;
        let after = f.after()?;
        let (page, token, offset) = if let Some((key, offset)) = f.cursor()? {
            let page: NativePage =
                self.transaction(ctx, &mut false, |tx| Pages::Native.load(tx, &key))?;
            ensure!(
                page.principal == principal
                    && page.region == region
                    && page.invoked_after == f.invoked_after
                    && page.max_results == f.max_results
                    && page.expires > now
                    && page.expires <= end,
                INVALID
            );
            (page, key, offset)
        } else {
            let keys = self.transaction(ctx, &mut false, |tx| {
                scoped(tx, |a| matches(a, principal, region))
            })?;
            let commands = summaries(keys, after, |id, a| self.get(ctx, a, id))?;
            let page = NativePage {
                principal: principal.into(),
                region: region.into(),
                invoked_after: f.invoked_after.into(),
                max_results: f.max_results,
                expires: end,
                commands,
            };
            let token = if page.commands.len() > f.max_results {
                self.transaction(ctx, &mut false, |tx| {
                    Pages::Native.save(tx, now, host, &page)
                })?
            } else {
                String::new()
            };
            (page, token, 0)
        };
        let mut seen = BTreeSet::new();
        ensure!(
            page.commands.iter().all(|c| seen.insert(&c.command_id)),
            INVALID
        );
        let (entries, next) = f.slice(page.commands, after, token, offset)?;
        for item in &entries {
            let a = self.retained_authority(ctx, principal, region, &item.command_id)?;
            let c = self
                .get(ctx, &a, &item.command_id)
                .map_err(|_| anyhow::anyhow!(INVALID))?;
            ensure!(
                c.requested_at == item.requested_at && c.request == item.request,
                INVALID
            );
        }
        Ok((entries, next))
    }
}
