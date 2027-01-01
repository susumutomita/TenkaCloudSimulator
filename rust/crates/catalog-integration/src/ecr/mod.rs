//! Check repository contents inside the authorized catalog delete transaction.
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook},
    ecr::empty,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::Row,
};

pub(super) const HOOKS: &[Attachment] = &[("ecr.DeleteRepository.record", Hook::Stored(check))];

fn check(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let force = q.input.get("force") == Some(&Raw::Bool(true));
    empty(tx, &row.arn, &row.name, q.env.account, force)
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
        assert!(empty(&tx, "repo-b", "b", "000000000000", false).is_ok());
        assert!(matches!(
            empty(&tx, "repo-a", "a", "000000000000", false),
            Err(Error::Modeled(e)) if e.code.as_deref() == Some("RepositoryNotEmptyException")
        ));
        assert!(empty(&tx, "repo-a", "a", "000000000000", true).is_ok());
        Ok(())
    }
}
