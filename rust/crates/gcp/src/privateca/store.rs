//! The stored resources. Documents are pools and templates. Times are
//! microseconds. A chain is the certificates in DER, that of the authority
//! first and the root last. All that belongs to an authority goes with its row.
use super::policy::Document;
use super::*;

pub(super) struct Row {
    pub seq: i64,
    pub location: String,
    pub id: String,
    pub spec: String,
    pub created: i64,
    pub updated: i64,
}

impl Row {
    pub fn name<T: Document>(&self) -> String {
        let ids = [self.location.clone(), self.id.clone()];
        name(&["locations", T::COLLECTION], &ids)
    }
    pub fn message<T: Document>(&self) -> Result<T> {
        Ok(serde_json::from_str(&self.spec)?)
    }
    /// As the API shows it.
    pub fn reply<T: Document>(&self) -> Result<Changed> {
        let mut reply = serde_json::to_value(self.message::<T>()?)?;
        reply["name"] = self.name::<T>().into();
        if T::IS_TIMED {
            reply["createTime"] = at(self.created);
            reply["updateTime"] = at(self.updated);
        }
        Ok((reply, T::MESSAGE))
    }
}

pub(super) fn documents<T: Document>(
    tx: &Transaction<'_>,
    rest: &str,
    values: &[&dyn ToSql],
) -> Result<Vec<Row>> {
    let all = [&[&PROJECT as &dyn ToSql, &T::COLLECTION], values].concat();
    let sql = format!(
        "SELECT seq, location, id, spec, created, updated FROM gcp_ca_documents WHERE project=? AND kind=? {rest}"
    );
    let row = |r: &rusqlite::Row<'_>| {
        Ok(Row {
            seq: r.get(0)?,
            location: r.get(1)?,
            id: r.get(2)?,
            spec: r.get(3)?,
            created: r.get(4)?,
            updated: r.get(5)?,
        })
    };
    tx.prepare(&sql)?
        .query_map(&*all, row)?
        .map(|row| Ok(row?))
        .collect()
}

/// The pool or template with these IDs in a path.
pub(super) fn document<T: Document>(tx: &Transaction<'_>, ids: &[String]) -> Result<Row> {
    documents::<T>(tx, "AND location=? AND id=?", &[&ids[0], &ids[1]])?
        .pop()
        .ok_or_else(|| not_found(&name(&["locations", T::COLLECTION], ids)))
}

pub(super) fn insert<T: Document>(
    tx: &Transaction<'_>,
    c: &Call<'_>,
    id: &str,
    message: &T,
) -> Result<Row> {
    let mut row = Row {
        seq: 0,
        location: c.call.ids[0].clone(),
        id: id.into(),
        spec: serde_json::to_string(message)?,
        created: c.micros(),
        updated: c.micros(),
    };
    let stored = documents::<T>(tx, "", &[])?;
    if stored
        .iter()
        .any(|s| s.location == row.location && s.id == id)
    {
        return Err(taken(&row.name::<T>()));
    }
    if stored.len() >= T::MOST {
        return Err(exhausted(format!(
            "The simulator stores at most {} {}. Delete one first.",
            T::MOST,
            T::COLLECTION
        )));
    }
    row.seq = tx.query_row(
        "INSERT INTO gcp_ca_documents(project, kind, location, id, spec, created, updated) VALUES(?,?,?,?,?,?,?) RETURNING seq",
        params![PROJECT, T::COLLECTION, row.location, id, row.spec, row.created, row.updated],
        |r| r.get(0),
    )?;
    Ok(row)
}

/// A stored certificate authority with its pool.
pub(super) struct Authority {
    pub seq: i64,
    pub pool: i64,
    /// Of the location, the pool and the authority.
    pub ids: Vec<String>,
    pub state: String,
    pub spec: CertificateAuthority,
    pub tier: String,
    pub publishes: bool,
    pub created: i64,
    pub updated: i64,
    pub deleted: Option<i64>,
    pub purge_at: Option<i64>,
    pub request: Vec<u8>,
    /// Empty until it is activated.
    pub chain: Vec<Certificate>,
    pub issued: i64,
    pub last_list: i64,
}

pub(super) fn authorities(
    tx: &Transaction<'_>,
    rest: &str,
    values: &[&dyn ToSql],
) -> Result<Vec<Authority>> {
    let all = [&[&PROJECT as &dyn ToSql], values].concat();
    tx.prepare(&format!(
        "SELECT a.seq, d.seq, d.location, d.id, d.spec, a.id, a.state, a.spec, a.created, a.updated, a.deleted, a.purge_at, a.request, a.chain, a.issued, a.last_crl
 FROM gcp_ca_authorities a JOIN gcp_ca_documents d ON d.seq=a.pool WHERE d.project=? {rest}"
    ))?
    .query_and_then(&*all, |r| {
        let pool: CaPool = serde_json::from_str(&r.get::<_, String>(4)?)?;
        let blob = |at| Ok::<_, Fault>(r.get::<_, Option<Vec<u8>>>(at)?.unwrap_or_default());
        Ok(Authority {
            seq: r.get(0)?,
            pool: r.get(1)?,
            ids: vec![r.get(2)?, r.get(3)?, r.get(5)?],
            tier: pool.tier,
            publishes: pool.publishing.is_some_and(|p| p.lists),
            state: r.get(6)?,
            spec: serde_json::from_str(&r.get::<_, String>(7)?)?,
            created: r.get(8)?,
            updated: r.get(9)?,
            deleted: r.get(10)?,
            purge_at: r.get(11)?,
            request: blob(12)?,
            chain: x509::parse_all(&blob(13)?)?,
            issued: r.get(14)?,
            last_list: r.get(15)?,
        })
    })?
    .collect()
}

/// The authority with these IDs in a path.
pub(super) fn authority(tx: &Transaction<'_>, ids: &[String]) -> Result<Authority> {
    let rest = "AND d.location=? AND d.id=? AND a.id=?";
    authorities(tx, rest, &[&ids[0], &ids[1], &ids[2]])?
        .pop()
        .ok_or_else(|| not_found(&name(AUTHORITY, ids)))
}

impl Authority {
    pub fn name(&self) -> String {
        name(AUTHORITY, &self.ids)
    }
    pub fn id(&self) -> &str {
        &self.ids[2]
    }

    /// Writes what can change.
    pub fn save(&self, tx: &Transaction<'_>) -> Result<()> {
        let chain: Vec<u8> = self.chain.iter().flat_map(|c| c.raw.clone()).collect();
        tx.execute(
            "UPDATE gcp_ca_authorities SET spec=?, state=?, updated=?, deleted=?, purge_at=?, chain=?, issued=?, last_crl=? WHERE seq=?",
            params![
                serde_json::to_string(&self.spec)?,
                self.state,
                self.updated,
                self.deleted,
                self.purge_at,
                (!chain.is_empty()).then_some(chain),
                self.issued,
                self.last_list,
                self.seq
            ],
        )?;
        Ok(())
    }

    /// Refuses when it is in another state than these.
    pub fn in_state(&self, why: &str, states: &[&str]) -> Result<()> {
        if states.contains(&&*self.state) {
            return Ok(());
        }
        Err(precondition(format!(
            "The certificate authority {} {why} in the state {}.",
            self.id(),
            self.state
        )))
    }

    /// As the API shows it.
    pub fn reply(&self) -> Result<Value> {
        let mut reply = serde_json::to_value(&self.spec)?;
        reply["name"] = self.name().into();
        reply["tier"] = (&*self.tier).into();
        reply["state"] = (&*self.state).into();
        reply["createTime"] = at(self.created);
        reply["updateTime"] = at(self.updated);
        if self.state == DELETED {
            reply["deleteTime"] = at(self.deleted.unwrap_or_default());
            reply["expireTime"] = at(self.purge_at.unwrap_or_default());
        }
        if !self.chain.is_empty() {
            let described: Result<Vec<Value>> = self.chain.iter().map(x509::description).collect();
            reply["pemCaCertificates"] = x509::encode_chain(&self.chain);
            reply["caCertificateDescriptions"] = described?.into();
        }
        Ok(reply)
    }
}

pub(super) const ENABLED: &str = "ENABLED";
pub(super) const DISABLED: &str = "DISABLED";
pub(super) const STAGED: &str = "STAGED";
pub(super) const AWAITING: &str = "AWAITING_USER_ACTIVATION";
pub(super) const DELETED: &str = "DELETED";

fn operations(c: &Call<'_>) -> Result<Vec<(String, Value)>> {
    c.transact(|m| {
        m.transaction()
            .prepare("SELECT id, document FROM gcp_ca_operations WHERE project=? AND location=? ORDER BY id")?
            .query_and_then(params![PROJECT, c.call.ids[0]], |r| {
                Ok((r.get(0)?, serde_json::from_str(&r.get::<_, String>(1)?)?))
            })?
            .collect()
    })
}

pub(super) fn get_operation(c: &Call<'_>) -> Result<Value> {
    let found = operations(c)?
        .into_iter()
        .find(|(id, _)| *id == c.call.ids[1]);
    found
        .map(|(_, document)| document)
        .ok_or_else(|| not_found(&name(&["locations", "operations"], &c.call.ids)))
}

pub(super) fn list_operations(c: &Call<'_>) -> Result<Value> {
    listed(c, "operations", operations(c)?)
}
