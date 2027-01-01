//! Configuration records only. A namespace can have at most one workgroup.
use super::*;
use crate::{
    references::Result as CatalogResult,
    store::{self, read},
};
use rusqlite::Transaction;

const MODEL: &str = "redshift-serverless";
const DEFAULT: &str = "defaultIamRoleArn";
pub(crate) const CHECKS: &[&str] = &[
    "redshift-serverless.CreateNamespace.check",
    "redshift-serverless.UpdateNamespace.check",
    "redshift-serverless.CreateWorkgroup.check",
    "redshift-serverless.UpdateWorkgroup.check",
];
pub(crate) const JOIN: &str = "redshift-serverless.Resources.workgroup.checkCreate";
pub(crate) const FREE: &str = "redshift-serverless.DeleteNamespace.checkDelete";
pub(crate) const PROJECT: &str = "redshift-serverless.Resources.namespace.projectResponse";

pub(crate) fn check(site: &str, v: &Fields) -> Checked {
    match site {
        "redshift-serverless.CreateNamespace.check" => {
            if data::reserved(text(v.get("namespaceName"))) {
                return Err(invalid(
                    "namespaceName must not be an Amazon Redshift reserved word.",
                ));
            }
            cluster::login(v, "adminUsername", "dbName")?;
            namespace(v)
        }
        "redshift-serverless.UpdateNamespace.check" => {
            namespace(v)?;
            let roles = v.contains_key("iamRoles");
            if v.contains_key(DEFAULT) != roles {
                return Err(invalid(
                    "defaultIamRoleArn and iamRoles must be updated together.",
                ));
            }
            one_setting(v, usize::from(roles))
        }
        "redshift-serverless.CreateWorkgroup.check" => workgroup(v),
        "redshift-serverless.UpdateWorkgroup.check" => {
            workgroup(v)?;
            one_setting(v, 0)
        }
        _ => Err(crate::authorize::internal()),
    }
}

fn one_setting(v: &Fields, paired: usize) -> Checked {
    // One name, one setting and optionally the other half of a role pair.
    if v.len() != 2 + paired {
        return Err(invalid(
            "An update changes exactly one setting; send one request per setting.",
        ));
    }
    Ok(())
}

fn namespace(v: &Fields) -> Checked {
    cluster::omit(
        v,
        &[
            "adminUserPassword",
            "manageAdminPassword",
            "adminPasswordSecretKmsKeyId",
        ],
        "is not accepted: the simulator never stores passwords, tokens or secrets. Omit it and create the record without one.",
    )?;
    let default = text(v.get(DEFAULT));
    let mut found = default.is_empty();
    if let Some(Raw::Array(roles)) = v.get("iamRoles") {
        for item in roles {
            let role = text(Some(item));
            if !cluster::role(role) {
                return Err(invalid("iamRoles must be IAM role ARNs."));
            }
            found |= role == default;
        }
    }
    if !found {
        return Err(invalid("defaultIamRoleArn must be one of iamRoles."));
    }
    Ok(())
}

fn workgroup(v: &Fields) -> Checked {
    if let Some(n) = number(v, "baseCapacity")
        && n != 4
        && (!(8..=1024).contains(&n) || n % 8 != 0 || (n > 512 && n % 32 != 0))
    {
        return Err(invalid(
            "baseCapacity must be 4, a multiple of 8 from 8 to 512, or a multiple of 32 up to 1024.",
        ));
    }
    cluster::omit(
        v,
        &["port"],
        "configures a network address or listener. None exists in the simulator, so it is not stored.",
    )
}

pub(crate) fn join(tx: &Transaction<'_>, group: &Row) -> CatalogResult<()> {
    let name = text(group.document.get("namespaceName"));
    match read::find_by(tx, MODEL, &group.region, "namespace", "", name, "name") {
        Ok(ns) => free(tx, &ns),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(Failure::from(Fault {
                kind: "notfound".into(),
                message: format!("The namespace {name} does not exist."),
            })
            .into())
        }
        Err(err) => Err(err.into()),
    }
}

// Do not inspect a replacement's dependents. A stale or missing owner is
// rejected by the catalog delete's sequence and generation comparison.
pub(crate) fn check_delete(tx: &Transaction<'_>, authorized: &Row) -> CatalogResult<()> {
    match read::find_arn(tx, MODEL, &authorized.arn) {
        Ok(current)
            if current.seq == authorized.seq && current.generation == authorized.generation =>
        {
            free(tx, &current)
        }
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(()),
        Err(e) => Err(e.into()),
    }
}

fn free(tx: &Transaction<'_>, namespace: &Row) -> CatalogResult<()> {
    for group in read::list(tx, MODEL, &namespace.region, "workgroup", "")? {
        if text(group.document.get("namespaceName")) == namespace.name {
            return Err(Failure::from(Fault {
                kind: "dependents".into(),
                message: format!(
                    "The namespace {} is associated with the workgroup {}.",
                    namespace.name, group.name
                ),
            })
            .into());
        }
    }
    Ok(())
}

pub(crate) struct NamespaceView;
impl Hooks for NamespaceView {
    fn project_response(
        &mut self,
        _: &Context<'_>,
        res: &serde_json::Value,
        doc: &mut Fields,
    ) -> Checked {
        if res["ProjectResponse"] != PROJECT {
            return Err(crate::authorize::internal());
        }
        if matches!(doc.get(DEFAULT),Some(Raw::String(s)) if s.is_empty()) {
            doc.remove(DEFAULT);
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn namespace_role_pair_is_one_setting_and_may_clear_the_default() {
        let site = "redshift-serverless.UpdateNamespace.check";
        let mut fields = Fields::from([
            ("namespaceName".into(), string("sales")),
            ("iamRoles".into(), Raw::Array(vec![])),
        ]);
        assert!(check(site, &fields).is_err());
        fields.insert(DEFAULT.into(), string(""));
        check(site, &fields).unwrap();
        fields.insert("logExports".into(), Raw::Array(vec![]));
        assert!(check(site, &fields).is_err());
        fields.remove("logExports");
        fields.insert(
            DEFAULT.into(),
            string("arn:aws:iam::000000000000:role/reader"),
        );
        assert!(check(site, &fields).is_err());
    }

    #[test]
    fn capacity_step_changes_above_512() {
        for n in [3, 4, 5, 8, 12, 504, 512, 520, 544, 1024, 1056] {
            let fields = Fields::from([("baseCapacity".into(), Raw::Number(n.to_string()))]);
            assert_eq!(
                workgroup(&fields).is_ok(),
                matches!(n, 4 | 8 | 504 | 512 | 544 | 1024),
                "{n}"
            );
        }
    }

    #[test]
    fn stale_owner_deletion_preserves_the_current_namespace_and_group() {
        use store::write::{delete_row, insert_row};
        let mut db = store::testing::db();
        let tx = db.transaction().unwrap();
        let ns = Row {
            service: MODEL.into(),
            region: "us-east-1".into(),
            kind: "namespace".into(),
            name: "sales".into(),
            id: "ns".into(),
            arn: "arn:local:ns".into(),
            seq: 2,
            generation: 1,
            ..Row::default()
        };
        let group = Row {
            kind: "workgroup".into(),
            name: "app".into(),
            id: "wg".into(),
            arn: "arn:local:wg".into(),
            seq: 3,
            document: Fields::from([("namespaceName".into(), string("sales"))]),
            ..ns.clone()
        };
        insert_row(&tx, &ns).unwrap();
        join(&tx, &group).unwrap();
        insert_row(&tx, &group).unwrap();
        assert!(join(&tx, &group).is_err());
        assert!(check_delete(&tx, &ns).is_err());
        for stale in [
            Row {
                seq: 1,
                ..ns.clone()
            },
            Row {
                generation: 2,
                ..ns.clone()
            },
            Row {
                arn: "arn:local:old".into(),
                ..ns.clone()
            },
        ] {
            check_delete(&tx, &stale).unwrap();
            assert!(matches!(delete_row(&tx, &stale), Err(store::Error::Stale)));
        }
        assert_eq!(read::find_arn(&tx, MODEL, &ns.arn).unwrap(), ns);
        assert_eq!(read::find_arn(&tx, MODEL, &group.arn).unwrap(), group);
    }
}
