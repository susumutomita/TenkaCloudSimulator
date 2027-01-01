use super::*;
use serde_json::json;

const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";

#[test]
fn a_stack_deletes_only_the_empty_repository_it_created() -> Result<()> {
    let mut db = store::testing::db();
    db.pragma_update(None, "foreign_keys", true)?;
    let input = json!({"repositoryName":"team/app","tags":[{"Key":"team","Value":"dev"}]});
    let declared = prepare(REGION, ACCOUNT, &input, OffsetDateTime::UNIX_EPOCH)?;
    let arn = "arn:aws:ecr:us-east-1:000000000000:repository/team/app";
    assert_eq!((declared.name(), declared.arn()), ("team/app", arn));
    assert_eq!(
        declared.uri(),
        "000000000000.dkr.ecr.us-east-1.amazonaws.com/team/app"
    );
    let mut asked = Vec::new();
    let refused = declared.authorize(|action, resource| {
        assert_eq!(resource, arn);
        asked.push(action.to_owned());
        if action == "ecr:TagResource" {
            Err("tags")
        } else {
            Ok(())
        }
    });
    assert_eq!(refused, Err("tags"));
    assert_eq!(asked, ["ecr:CreateRepository", "ecr:TagResource"]);
    assert!(
        prepare(
            REGION,
            ACCOUNT,
            &json!({"repositoryName":"A"}),
            OffsetDateTime::UNIX_EPOCH
        )
        .is_err()
    );

    let tx = db.transaction()?;
    let sequence = declared.create(&tx)?.to_string();
    assert!(declared.create(&tx).is_err());
    tx.execute_batch(
        "INSERT INTO aws_ecr_manifests VALUES('d','{}');
         INSERT INTO aws_ecr_images(repository,digest,media,artifact,pushed)
         VALUES('arn:aws:ecr:us-east-1:000000000000:repository/team/app','d','','',0);",
    )?;
    let mut deletion = Deletion {
        region: REGION,
        account: ACCOUNT,
        name: "team/app",
        sequence: &sequence,
        empty_on_delete: false,
    };
    assert!(
        matches!(deletion.delete(&tx), Err(Kept::Images(m)) if m.ends_with("still contains images"))
    );
    deletion.empty_on_delete = true;
    deletion.sequence = "0";
    assert!(matches!(deletion.check(&tx), Err(Kept::Replaced)));
    deletion.sequence = &sequence;
    assert!(deletion.delete(&tx).is_ok() && deletion.delete(&tx).is_ok());
    let left: i64 = tx.query_row(
        "SELECT (SELECT count(*) FROM aws_ecr_images)+(SELECT count(*) FROM aws_ecr_manifests)",
        [],
        |r| r.get(0),
    )?;
    assert_eq!(left, 0);
    Ok(())
}
