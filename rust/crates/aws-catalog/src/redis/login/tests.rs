use super::*;
use crate::{
    ports,
    raw::json_object,
    store::{testing::db, write},
};

fn insert(db: &Connection, kind: &str, name: &str, json: &str) -> Row {
    let row = Row {
        service: "memorydb".into(),
        region: "us-east-1".into(),
        kind: kind.into(),
        id: name.into(),
        name: name.into(),
        arn: format!("arn:aws:memorydb:us-east-1:123456789012:{kind}/{name}"),
        document: json_object(json.as_bytes()).unwrap(),
        seq: match kind {
            "cluster" => 1,
            "acl" => 2,
            _ => 3,
        },
        generation: 1,
        ..Row::default()
    };
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
    row
}

fn change(db: &Connection, row: &mut Row, json: &str) {
    row.document = json_object(json.as_bytes()).unwrap();
    let tx = db.unchecked_transaction().unwrap();
    write::update_row(&tx, row).unwrap();
    tx.commit().unwrap();
    row.generation += 1;
}

fn access(db: &Connection, owner: &Row, user: &User) -> Result<Access, Error> {
    ports::owned(db, owner, |tx, current| Ok(user.access(tx, &current))).unwrap()
}

const PRIVATE: &str =
    r#"{"Phase":"available","NumShards":1,"ACLName":"readers","EngineVersion":"7.0"}"#;
const PUBLIC: &str =
    r#"{"Phase":"available","NumShards":1,"ACLName":"open-access","EngineVersion":"6.2"}"#;

#[test]
fn elasticache_uses_only_the_endpoint_even_for_named_local_identities() {
    let db = db();
    for kind in ["cacheCluster", "replicationGroup"] {
        let row = Row {
            service: "elasticache".into(),
            kind: kind.into(),
            arn: "cache".into(),
            ..Row::default()
        };
        let user = lookup(&db, &row, "reader").unwrap();
        assert_eq!(user.name, DEFAULT);
        assert_eq!(user.action, "elasticache:Connect");
        assert_eq!(user.resources, ["cache"]);
        assert!(!user.iam);
        assert!(user.access(&db, &row).unwrap().on);
    }
}

#[test]
fn changes_to_cluster_acl_apply_to_existing_clients_and_new_logins() {
    let db = db();
    let mut cache = insert(&db, "cluster", "example", PUBLIC);
    let owner = cache.clone();
    let local = lookup(&db, &owner, "reader").unwrap();
    assert_eq!(local.name, "default");
    assert_eq!(
        local.resources[1],
        "arn:aws:memorydb:us-east-1:123456789012:user/default"
    );
    assert!(!local.iam);
    assert!(access(&db, &owner, &local).is_ok());
    change(&db, &mut cache, PRIVATE);
    assert!(matches!(access(&db, &owner, &local), Err(Error::User(_))));
    let reader = lookup(&db, &owner, "reader").unwrap();
    assert!(reader.iam);
    assert_eq!(reader.action, "memorydb:Connect");
    assert_eq!(reader.resources[0], owner.arn);
    assert_eq!(
        reader.resources[1],
        "arn:aws:memorydb:us-east-1:123456789012:user/reader"
    );
    assert!(matches!(access(&db, &owner, &reader), Err(Error::Store(_))));
    change(&db, &mut cache, PUBLIC);
    assert!(matches!(access(&db, &owner, &reader), Err(Error::User(_))));
}

#[test]
fn acl_membership_and_user_access_are_reread_in_the_command_transaction() {
    let db = db();
    let cache = insert(&db, "cluster", "example", PRIVATE);
    let mut acl = insert(
        &db,
        "acl",
        "readers",
        r#"{"Phase":"active","UserNames":["reader"]}"#,
    );
    let mut user = insert(&db, "user", "reader", r#"{"AccessString":"on ~a:* +get"}"#);
    let reader = lookup(&db, &cache, "reader").unwrap();
    let rules = access(&db, &cache, &reader).unwrap();
    let get = crate::redis::command::get("get").unwrap();
    assert_eq!(
        rules.refuses(get, &[b"GET".to_vec(), b"a:1".to_vec()], || false),
        None
    );
    assert!(
        rules
            .refuses(get, &[b"GET".to_vec(), b"b:1".to_vec()], || false)
            .is_some()
    );
    change(&db, &mut user, r#"{"AccessString":"off"}"#);
    assert_eq!(
        access(&db, &cache, &reader).unwrap_err().to_string(),
        "the user may not use this cache: its access string does not switch it on"
    );
    change(&db, &mut user, r#"{"AccessString":"on +@invalid"}"#);
    assert_eq!(
        access(&db, &cache, &reader).unwrap_err().to_string(),
        r#"the user may not use this cache: the simulator does not evaluate the access rule "+@invalid""#
    );
    change(&db, &mut acl, r#"{"Phase":"active","UserNames":[]}"#);
    assert_eq!(
        access(&db, &cache, &reader).unwrap_err().to_string(),
        DENIED
    );
    change(&db, &mut acl, r#"{"Phase":"active","UserNames":null}"#);
    assert!(matches!(access(&db, &cache, &reader), Err(Error::Store(_))));
}

#[test]
fn iam_needs_supported_version_and_well_formed_cluster() {
    let db = db();
    let mut cache = insert(
        &db,
        "cluster",
        "example",
        r#"{"Phase":"available","NumShards":1,"ACLName":"readers","EngineVersion":"6.2"}"#,
    );
    assert!(matches!(
        lookup(&db, &cache, "reader"),
        Err(Error::Rejected)
    ));
    for doc in [
        r#"{"Phase":"available","NumShards":0,"ACLName":"open-access"}"#,
        r#"{"NumShards":1,"ACLName":"open-access"}"#,
        r#"{"Phase":"available","NumShards":1,"ACLName":"open-access","TLSEnabled":"false"}"#,
    ] {
        change(&db, &mut cache, doc);
        assert!(matches!(
            lookup(&db, &cache, "reader"),
            Err(Error::Store(store::Error::Invalid(_)))
        ));
    }
}
