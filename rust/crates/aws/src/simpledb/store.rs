//! SimpleDB uses the simulator's transaction for both condition evaluation
//! and mutation. The caller commits only after read-back checks succeed.
mod page;
#[cfg(test)]
mod tests;
use crate::parameters::wire::encode;
use rusqlite::{Connection, OptionalExtension, Transaction};
use std::collections::BTreeSet;
use tenka_sim_core::Host;
use tenka_sim_rules::simpledb::{
    self as rules, Attributes, Condition, INVALID, Removals, Replace, Result,
};

const INTERNAL: &str = "InternalError";
const ATTRS: &str = "SELECT attributes FROM aws_simpledb_items WHERE account=? AND region=? AND domain=? AND name=?";
fn sql(_: rusqlite::Error) -> &'static str {
    INTERNAL
}

#[derive(Default, Debug)]
pub(crate) struct Stats {
    pub item_count: i64,
    pub item_names_size_bytes: i64,
    pub attribute_name_count: i64,
    pub attribute_names_size_bytes: i64,
    pub attribute_value_count: i64,
    pub attribute_values_size_bytes: i64,
    pub timestamp: i64,
}

pub(crate) struct Store<'a> {
    db: &'a Connection,
    account: &'a str,
    region: &'a str,
    key: &'a [u8; 32],
}
impl<'a> Store<'a> {
    pub(crate) fn new(
        tx: &'a Transaction<'_>,
        account: &'a str,
        region: &'a str,
        key: &'a [u8; 32],
    ) -> Self {
        Self {
            db: tx,
            account,
            region,
            key,
        }
    }
    fn require(&self, domain: &str) -> Result<()> {
        self.db
            .query_row(
                "SELECT 1 FROM aws_simpledb_domains WHERE account=? AND region=? AND name=?",
                [self.account, self.region, domain],
                |_| Ok(()),
            )
            .optional()
            .map_err(sql)?
            .ok_or("NoSuchDomain")
    }
    pub(crate) fn create(&self, domain: &str) -> Result<()> {
        rules::domain_scope(self.account, self.region, domain)?;
        self.db
            .execute(
                "INSERT INTO aws_simpledb_domains(account,region,name) VALUES(?,?,?)
            ON CONFLICT(account,region,name) DO NOTHING",
                [self.account, self.region, domain],
            )
            .map_err(sql)?;
        self.require(domain)
    }
    pub(crate) fn delete(&self, domain: &str) -> Result<()> {
        rules::domain_scope(self.account, self.region, domain)?;
        let scope = [self.account, self.region, domain];
        self.db
            .execute(
                "DELETE FROM aws_simpledb_items WHERE account=? AND region=? AND domain=?",
                scope,
            )
            .map_err(sql)?;
        self.db
            .execute(
                "DELETE FROM aws_simpledb_domains WHERE account=? AND region=? AND name=?",
                scope,
            )
            .map_err(sql)?;
        let remaining: i64 = self
            .db
            .query_row(
                "SELECT
            (SELECT count(*) FROM aws_simpledb_domains WHERE account=?1 AND region=?2 AND name=?3)+
            (SELECT count(*) FROM aws_simpledb_items WHERE account=?1 AND region=?2 AND domain=?3)",
                scope,
                |r| r.get(0),
            )
            .map_err(sql)?;
        (remaining == 0).then_some(()).ok_or(INTERNAL)
    }
    pub(crate) fn metadata(&self, host: &dyn Host, domain: &str) -> Result<Stats> {
        rules::domain_scope(self.account, self.region, domain)?;
        self.require(domain)?;
        let mut query = self
            .db
            .prepare(
                "SELECT name, attributes FROM aws_simpledb_items
            WHERE account=? AND region=? AND domain=?",
            )
            .map_err(sql)?;
        let mut rows = query
            .query([self.account, self.region, domain])
            .map_err(sql)?;
        let mut stats = Stats::default();
        let mut names = BTreeSet::new();
        while let Some(row) = rows.next().map_err(sql)? {
            let name: String = row.get(0).map_err(sql)?;
            let raw: String = row.get(1).map_err(sql)?;
            let attrs: Attributes = serde_json::from_str(&raw).map_err(|_| INTERNAL)?;
            stats.item_count += 1;
            stats.item_names_size_bytes += name.len() as i64;
            for (name, values) in attrs {
                let size = name.len() as i64;
                if names.insert(name) {
                    stats.attribute_name_count += 1;
                    stats.attribute_names_size_bytes += size;
                }
                stats.attribute_value_count += values.len() as i64;
                stats.attribute_values_size_bytes +=
                    values.iter().map(|v| v.len() as i64).sum::<i64>();
            }
        }
        stats.timestamp = host.unix_millis().div_euclid(1000);
        Ok(stats)
    }

    fn current(
        &self,
        domain: &str,
        item: &str,
        expected: Option<&Condition>,
    ) -> Result<Attributes> {
        self.require(domain)?;
        let raw: Option<String> = self
            .db
            .query_row(ATTRS, [self.account, self.region, domain, item], |r| {
                r.get(0)
            })
            .optional()
            .map_err(sql)?;
        let values = match raw {
            None => Attributes::new(),
            Some(text) => serde_json::from_str(&text).map_err(|_| INTERNAL)?,
        };
        if let Some(c) = expected {
            c.check(&values)?;
        }
        Ok(values)
    }

    fn save(&self, domain: &str, item: &str, values: &Attributes) -> Result<()> {
        let key = [self.account, self.region, domain, item];
        if values.is_empty() {
            self.db.execute("DELETE FROM aws_simpledb_items WHERE account=? AND region=? AND domain=? AND name=?",key).map_err(sql)?;
            let remaining = self
                .db
                .query_row(ATTRS, key, |_| Ok(()))
                .optional()
                .map_err(sql)?;
            return remaining.is_none().then_some(()).ok_or(INTERNAL);
        }
        let text = encode(values);
        self.db.execute("INSERT INTO aws_simpledb_items(account,region,domain,name,attributes) VALUES(?,?,?,?,?)
            ON CONFLICT(account,region,domain,name) DO UPDATE SET attributes=excluded.attributes",
            [self.account,self.region,domain,item,&text]).map_err(sql)?;
        let saved: String = self.db.query_row(ATTRS, key, |r| r.get(0)).map_err(sql)?;
        (saved == text).then_some(()).ok_or(INTERNAL)
    }
    pub(crate) fn put(
        &self,
        domain: &str,
        item: &str,
        values: &Attributes,
        replace: &Replace,
        expected: Option<&Condition>,
    ) -> Result<()> {
        rules::item_scope(self.account, self.region, domain, item)?;
        rules::validate_put(values, replace)?;
        let current = self.current(domain, item, expected)?;
        self.save(domain, item, &rules::merge(current, values, replace)?)
    }
    pub(crate) fn get(&self, domain: &str, item: &str, names: &[String]) -> Result<Attributes> {
        rules::item_scope(self.account, self.region, domain, item)?;
        if names.iter().any(|s| !rules::valid_text(s, false)) {
            return Err(INVALID);
        }
        let mut current = self.current(domain, item, None)?;
        if !names.is_empty() {
            let filter: BTreeSet<_> = names.iter().collect();
            current.retain(|k, _| filter.contains(k));
        }
        Ok(current)
    }
    pub(crate) fn remove(
        &self,
        domain: &str,
        item: &str,
        remove: &Removals,
        expected: Option<&Condition>,
    ) -> Result<()> {
        rules::item_scope(self.account, self.region, domain, item)?;
        let mut current = self.current(domain, item, expected)?;
        remove.apply(&mut current);
        self.save(domain, item, &current)
    }
}
