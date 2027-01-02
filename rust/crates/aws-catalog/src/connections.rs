//! Operator-approved CodeConnections handshakes. Only configured names
//! reach the catalog. Both endpoint spellings use the same storage scope.
use crate::{
    raw::Raw,
    store::{Error, Result, Row, read, write},
};
use rusqlite::Connection;
use std::collections::BTreeSet;

/// The name of an available connection, or why it cannot be used.
pub fn available(db: &Connection, arn: &str) -> Result<std::result::Result<String, String>> {
    let row = match read::find_arn(db, "codeconnections", arn) {
        Ok(row) => row,
        Err(Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Ok(Err(format!("The connection {arn} does not exist.")));
        }
        Err(error) => return Err(error),
    };
    let status = row.document.get("ConnectionStatus");
    Ok(match status {
        Some(Raw::String(status)) if status == "AVAILABLE" => Ok(row.name),
        _ => Err(format!(
            "The connection {arn} is not available. Its handshake is not complete."
        )),
    })
}

#[derive(Clone, Default)]
pub struct Connections(pub BTreeSet<String>);

impl Connections {
    fn connected(&self, row: &Row) -> bool {
        self.0.contains(&row.name)
            && matches!(row.document.get("ProviderType"), Some(Raw::String(name)) if name=="GitHub")
    }

    /// CreateConnection record hook, after replay resolution and before insertion.
    pub fn record(&self, row: &mut Row) {
        if self.connected(row) {
            row.document
                .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
        }
    }

    /// Load all rows first. Commit each successful transition separately, as
    /// in the Go startup loop, retaining its original sequence and identity.
    pub fn complete(&self, db: &Connection) -> Result<()> {
        if self.0.is_empty() {
            return Ok(());
        }
        for mut row in read::list_kind(db, "codeconnections", "connection")? {
            if !matches!(row.document.get("ConnectionStatus"),Some(Raw::String(status)) if status=="PENDING")
                || !self.connected(&row)
            {
                continue;
            }
            row.document
                .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
            let tx = db.unchecked_transaction()?;
            write::update_row(&tx, &row)?;
            tx.commit()?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::testing;

    fn pending(id: &str, name: &str, provider: &str) -> Row {
        let mut row = Row {
            service: "codeconnections".into(),
            kind: "connection".into(),
            id: id.into(),
            name: name.into(),
            region: "us-east-1".into(),
            arn: format!("arn:aws:codeconnections:us-east-1:000000000000:connection/{id}"),
            generation: 1,
            ..Row::default()
        };
        row.document
            .insert("ConnectionStatus".into(), Raw::String("PENDING".into()));
        if !provider.is_empty() {
            row.document
                .insert("ProviderType".into(), Raw::String(provider.into()));
        }
        row.tags.insert("team".into(), "green".into());
        row
    }

    fn insert(db: &Connection, rows: &mut [Row]) {
        let tx = db.unchecked_transaction().unwrap();
        for row in rows {
            row.seq = write::next_seq(&tx).unwrap();
            write::insert_row(&tx, row).unwrap();
        }
        tx.commit().unwrap();
    }

    #[test]
    fn new_connection_needs_exact_name_and_provider() {
        let allowed = Connections(BTreeSet::from(["tides".into()]));
        for (name, provider) in [
            ("Tides", "GitHub"),
            ("tides", "GitHubEnterpriseServer"),
            ("tides", "github"),
            ("tides", ""),
        ] {
            let mut row = pending("one", name, provider);
            let original = row.clone();
            allowed.record(&mut row);
            assert_eq!(row, original);
        }
        let mut row = pending("two", "tides", "GitHub");
        allowed.record(&mut row);
        assert_eq!(
            row.document["ConnectionStatus"],
            Raw::String("AVAILABLE".into())
        );
    }

    #[test]
    fn startup_updates_pending_across_regions_once() {
        let db = testing::db();
        let allowed = Connections(BTreeSet::from(["tides".into()]));
        let mut rows = [
            pending("one", "tides", "GitHub"),
            pending("two", "tides", "GitHub"),
            pending("three", "rocks", "GitHub"),
            pending("four", "tides", "Bitbucket"),
            pending("five", "tides", "GitHub"),
            pending("six", "tides", "GitHub"),
        ];
        rows[1].region = "eu-west-1".into();
        rows[1].arn = "arn:aws:codestar-connections:eu-west-1:000000000000:connection/two".into();
        rows[4]
            .document
            .insert("ConnectionStatus".into(), Raw::String("ERROR".into()));
        rows[5].kind = "host".into();
        insert(&db, &mut rows);
        allowed.complete(&db).unwrap();
        allowed.complete(&db).unwrap();
        for (i, mut expected) in rows.into_iter().enumerate() {
            if i < 2 {
                expected
                    .document
                    .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
                expected.generation += 1;
            }
            assert_eq!(
                read::find_arn(&db, &expected.service, &expected.arn).unwrap(),
                expected
            );
        }
    }

    #[test]
    fn no_configuration_skips_loading_and_bad_data_prevents_updates() {
        let db = testing::db();
        let mut rows = [
            pending("one", "tides", "GitHub"),
            pending("two", "tides", "GitHub"),
        ];
        insert(&db, &mut rows);
        db.execute(
            "UPDATE aws_catalog_resources SET document='invalid' WHERE id='two'",
            [],
        )
        .unwrap();
        Connections::default().complete(&db).unwrap();
        assert!(
            Connections(BTreeSet::from(["tides".into()]))
                .complete(&db)
                .is_err()
        );
        assert_eq!(
            read::find_arn(&db, &rows[0].service, &rows[0].arn).unwrap(),
            rows[0]
        );
    }
}
