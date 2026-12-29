use super::*;
use rusqlite::params;

pub(in crate::ec2) fn canonical(value: &impl Serialize) -> Result<String> {
    Ok(serde_json::to_string(value)
        .map_err(Error::cause)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

fn decode(raw: &str, lease: Option<String>) -> Result<Lease> {
    if raw.len() > 4096 {
        return Err(Error::invalid());
    }
    let r: Lease = serde_json::from_str(raw).map_err(|_| Error::invalid())?;
    if !r.valid()
        || lease.is_some() == r.intent.lease.is_empty()
        || lease.unwrap_or_default() != r.intent.lease
        || canonical(&r)? != raw
    {
        return Err(Error::invalid());
    }
    Ok(r)
}

pub(in crate::ec2) fn read(tx: &Transaction<'_>, owner: &Owner) -> Result<(Lease, String)> {
    let (raw, lease): (String, Option<String>) = tx.query_row(
        "SELECT record,lease FROM aws_ec2_guest_leases WHERE account=? AND region=? AND instance=?",
        params![owner.account, owner.region, owner.instance],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    let record = decode(&raw, lease)?;
    if record.owner != *owner {
        return Err(Error::invalid());
    }
    Ok((record, raw))
}

pub(super) fn compare(tx: &Transaction<'_>, expected: &Lease) -> Result<String> {
    let (current, raw) = read(tx, &expected.owner)?;
    if current != *expected {
        return Err(Error::invalid());
    }
    Ok(raw)
}

pub(super) fn write(tx: &Transaction<'_>, record: &Lease, old: Option<&str>) -> Result<()> {
    if !record.valid() {
        return Err(Error::invalid());
    }
    let raw = canonical(record)?;
    if raw.len() > 4096 {
        return Err(Error::invalid());
    }
    let owner = &record.owner;
    let lease = (!record.intent.lease.is_empty()).then_some(&record.intent.lease);
    let changed = match old {
        None => tx.execute(
            "INSERT INTO aws_ec2_guest_leases(account,region,instance,record,lease)
            SELECT ?,?,?,?,? WHERE (SELECT count(*) FROM aws_ec2_guest_leases)<?",
            params![
                owner.account,
                owner.region,
                owner.instance,
                raw,
                lease,
                LIMIT as i64
            ],
        )?,
        Some(old) => tx.execute(
            "UPDATE aws_ec2_guest_leases SET record=?,lease=?
            WHERE account=? AND region=? AND instance=? AND record=?",
            params![raw, lease, owner.account, owner.region, owner.instance, old],
        )?,
    };
    if changed != 1 || compare(tx, record)? != raw {
        return Err(Error::invalid());
    }
    Ok(())
}

impl<B: Backend> Store<B> {
    pub fn new(db: Database, backend: Arc<B>) -> Result<Self> {
        db.lock()
            .map_err(|_| Error::invalid())?
            .execute_batch(include_str!(
                "../../../../../generated/schema/source-aws_ec2_guest_leases.sql"
            ))?;
        Ok(Self { db, backend })
    }

    // All SQLite work is synchronous and bounded by one short transaction.
    // Dispatch/observe happen only after this function has dropped the lock.
    pub(in crate::ec2) fn transaction<T>(
        &self,
        ctx: &Context,
        run: impl FnOnce(&Transaction<'_>) -> Result<T>,
    ) -> Result<T> {
        ctx.check().map_err(Error::cause)?;
        let mut connection = self.db.lock().map_err(|_| Error::invalid())?;
        ctx.check().map_err(Error::cause)?;
        let tx = connection.transaction()?;
        let value = run(&tx)?;
        ctx.check().map_err(Error::cause)?;
        tx.commit()?;
        Ok(value)
    }
    pub fn get(&self, ctx: &Context, owner: &Owner) -> Result<Lease> {
        if !owner.valid() {
            return Err(Error::invalid());
        }
        let mut candidate = None;
        self.transaction(ctx, |tx| {
            let (record, _) = read(tx, owner)?;
            candidate = Some(record.clone());
            Ok(record)
        })
        .map_err(|err| match candidate {
            Some(record) => err.with(&record),
            None => err,
        })
    }
    pub(super) fn replace(&self, ctx: &Context, expected: &Lease, next: Lease) -> Result<Lease> {
        self.transaction(ctx, |tx| {
            let raw = compare(tx, expected)?;
            write(tx, &next, Some(&raw))?;
            Ok(next)
        })
    }
    pub fn list(
        &self,
        ctx: &Context,
        account: &str,
        region: &str,
        after: &str,
        limit: usize,
    ) -> Result<Vec<Lease>> {
        if account != ACCOUNT
            || !name(region)
            || !after.is_empty() && !name(after)
            || !(1..=100).contains(&limit)
        {
            return Err(Error::invalid());
        }
        self.transaction(ctx, |tx| {
            let mut statement = tx.prepare(
                "SELECT instance,record,lease FROM aws_ec2_guest_leases
                WHERE account=? AND region=? AND instance>? ORDER BY instance LIMIT ?",
            )?;
            let mut rows = statement.query(params![account, region, after, limit as i64])?;
            let mut records = Vec::new();
            while let Some(row) = rows.next()? {
                let instance: String = row.get(0)?;
                let raw: String = row.get(1)?;
                let r = decode(&raw, row.get(2)?)?;
                if r.owner.account != account
                    || r.owner.region != region
                    || r.owner.instance != instance
                {
                    return Err(Error::invalid());
                }
                records.push(r);
            }
            Ok(records)
        })
    }
}
