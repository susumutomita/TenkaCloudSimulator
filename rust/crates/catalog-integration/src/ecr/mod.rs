//! Amazon ECR: the repositories of the catalog and the images in them.
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook},
    ecr::check_contents,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    store::Row,
};

mod images;
pub mod registry;
pub mod setting;
mod store;

pub(super) const HOOKS: &[Attachment] = &[
    ("ecr.DeleteRepository.record", Hook::Stored(check)),
    (
        "ecr.GetAuthorizationToken.handle",
        Hook::Handle(images::token),
    ),
    ("ecr.ListImages.handle", Hook::Handle(images::list)),
    ("ecr.DescribeImages.handle", Hook::Handle(images::describe)),
    ("ecr.BatchGetImage.handle", Hook::Handle(images::get)),
    ("ecr.BatchDeleteImage.handle", Hook::Handle(images::delete)),
];

fn check(q: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    let force = q.input.get("force") == Some(&Raw::Bool(true));
    check_contents(tx, &row.arn, &row.name, q.env.account, force)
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
