use super::*;
use rusqlite::params;

#[derive(Debug, Clone)]
pub struct Status {
    pub record: Record,
    pub state: String,
    pub revision: i64,
    pub recovery_required: bool,
}

impl<B: Backend, R: Issued, T: Persistent> Coordinator<B, R, T> {
    pub(super) fn prepare(&self, ctx: &Context, e: &Entry<R, T>) -> Result<()> {
        self.store.transaction(ctx, |tx| {
            let lease = &e.record.issuance.lease;
            let o = &lease.owner;
            if lease::read(tx, o)?.0 != *lease {
                return Err(Error::invalid());
            }
            if !o.profile_name.is_empty()
                && !crate::roles::guest_profile(tx, &o.profile_name)?
                    .is_some_and(|(_, id)| id == o.profile_id)
            {
                return Err(Error::invalid());
            }
            const INSERT: &str = "INSERT INTO aws_ec2_guest_attachments
                (account,region,instance,profile_name,profile_id,lease,record,state,revision)
                SELECT ?,?,?,?,?,?,?,'preparing',1
                WHERE (SELECT count(*) FROM aws_ec2_guest_attachments)<?";
            let rows = tx.execute(
                INSERT,
                params![
                    o.account,
                    o.region,
                    o.instance,
                    o.profile_name,
                    o.profile_id,
                    lease.intent.lease,
                    e.raw,
                    lease::LIMIT as i64
                ],
            )?;
            if rows != 1 {
                return Err(Error::invalid());
            }
            Ok(())
        })
    }
    pub(super) fn transition(
        &self,
        ctx: &Context,
        e: &Entry<R, T>,
        from: &str,
        to: &str,
    ) -> Result<()> {
        let o = &e.record.issuance.lease.owner;
        self.store.transaction(ctx, |tx| {
            let rows = tx.execute(
                "UPDATE aws_ec2_guest_attachments SET state=?,revision=revision+1
                WHERE account=? AND region=? AND instance=? AND record=? AND state=?",
                params![to, o.account, o.region, o.instance, e.raw, from],
            )?;
            if rows != 1 {
                return Err(Error::pending());
            }
            Ok(())
        })
    }
    pub(super) fn publish(&self, ctx: &Context, e: &Entry<R, T>) -> Result<()> {
        let _journal = e.journal.lock().unwrap();
        if e.progress.lock().unwrap().sealed {
            return Err(Error::pending());
        }
        self.transition(ctx, e, "preparing", "attached")
            .map_err(Error::pending_with)?;
        let mut s = e.progress.lock().unwrap();
        if s.sealed || ctx.is_cancelled() {
            return Err(Error::pending());
        }
        let scope = s
            .attachment
            .as_ref()
            .and_then(|h| h.scope())
            .ok_or_else(Error::pending)?
            .clone();
        s.scope = Some(scope);
        Ok(())
    }
    pub(super) fn seal_record(&self, ctx: &Context, e: &Entry<R, T>) -> Result<()> {
        let o = &e.record.issuance.lease.owner;
        self.store.transaction(ctx, |tx| {
            const SEAL: &str = "UPDATE aws_ec2_guest_attachments
                SET state=CASE WHEN state='locally_drained' THEN state ELSE 'seal_pending' END,
                    revision=revision+1
                WHERE account=? AND region=? AND instance=? AND record=?";
            let rows = tx.execute(SEAL, params![o.account, o.region, o.instance, e.raw])?;
            if rows != 1 {
                return Err(Error::pending());
            }
            Ok(())
        })
    }
    pub fn get(&self, ctx: &Context, o: &Owner) -> Result<Status> {
        if !o.valid() {
            return Err(Error::invalid());
        }
        let (raw, state, revision): (String, String, i64) = self.store.transaction(ctx, |tx| {
            Ok(tx.query_row(
                "SELECT record,state,revision FROM aws_ec2_guest_attachments
                WHERE account=? AND region=? AND instance=?",
                params![o.account, o.region, o.instance],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )?)
        })?;
        let record = saved::decode(&raw)?;
        if record.issuance.lease.owner != *o
            || revision < 1
            || !matches!(
                state.as_str(),
                "preparing" | "attached" | "seal_pending" | "locally_drained"
            )
        {
            return Err(Error::invalid());
        }
        let entry = self.entries.lock().unwrap().get(o).cloned();
        let mut recovery_required = state != "locally_drained";
        if let Some(e) = entry.filter(|e| e.raw == raw) {
            let s = e.progress.lock().unwrap();
            recovery_required &= s.sealed || s.constructing || s.owner.is_none();
        }
        Ok(Status {
            record,
            state,
            revision,
            recovery_required,
        })
    }
}
