//! Check repository contents inside the authorized catalog delete transaction.
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook},
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row},
    value::Failure,
};

pub(super) const HOOKS: &[Attachment] = &[("ecr.DeleteRepository.record", Hook::Stored(check))];

fn check(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let force = q.input.get("force") == Some(&Raw::Bool(true));
    check_contents(tx, &row.arn, &row.name, q.env.account, force)
}

fn check_contents(
    tx: &Transaction<'_>,
    arn: &str,
    name: &str,
    account: &str,
    force: bool,
) -> Result<()> {
    let populated: bool = tx
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ecr_images WHERE repository=?)",
            [arn],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if populated && !force {
        return Err(Failure {
            fields: Default::default(),
            code: Some("RepositoryNotEmptyException".into()),
            fault: Fault {
                kind: "conflict".into(),
                message: format!("The repository with name '{name}' in registry with id '{account}' cannot be deleted because it still contains images"),
            },
        }.into());
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_aws_catalog::references::Error;

    #[test]
    fn only_images_of_the_selected_repository_require_force() -> rusqlite::Result<()> {
        let mut db = rusqlite::Connection::open_in_memory()?;
        let tx = db.transaction()?;
        tx.execute_batch(
            "CREATE TABLE aws_ecr_images(repository TEXT);
                          INSERT INTO aws_ecr_images VALUES ('repo-a');",
        )?;
        assert!(check_contents(&tx, "repo-b", "b", "000000000000", false).is_ok());
        assert!(matches!(
            check_contents(&tx, "repo-a", "a", "000000000000", false),
            Err(Error::Modeled(e)) if e.code.as_deref() == Some("RepositoryNotEmptyException")
        ));
        assert!(check_contents(&tx, "repo-a", "a", "000000000000", true).is_ok());
        Ok(())
    }
}
