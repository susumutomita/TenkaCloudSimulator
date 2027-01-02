//! CodeArtifact package metadata only. Never select asset bodies.
use super::*;
use rusqlite::{OptionalExtension, params};
pub(crate) const HOOKS: &[Attachment] = &[
    ("codeartifact.ListPackages.check", Hook::Check(filters)),
    ("codeartifact.ListPackages.handle", Hook::Handle(read)),
    ("codeartifact.DescribePackage.check", Hook::Check(namespace)),
    ("codeartifact.DescribePackage.handle", Hook::Handle(read)),
    (
        "codeartifact.ListPackageVersions.check",
        Hook::Check(versions),
    ),
    (
        "codeartifact.ListPackageVersions.handle",
        Hook::Handle(read),
    ),
    (
        "codeartifact.DescribePackageVersion.check",
        Hook::Check(namespace),
    ),
    (
        "codeartifact.DescribePackageVersion.handle",
        Hook::Handle(read),
    ),
    (
        "codeartifact.ListPackageVersionAssets.check",
        Hook::Check(namespace),
    ),
    (
        "codeartifact.ListPackageVersionAssets.handle",
        Hook::Handle(read),
    ),
];
fn invalid(msg: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", msg)
}

fn missing(what: &str) -> Failure {
    attach::fault(
        "notfound",
        "ResourceNotFoundException",
        format!("The {what} does not exist."),
    )
}

fn filters(v: &mut Fields) -> attach::Checked {
    for key in ["publish", "upstream"] {
        if v.contains_key(key) {
            return Err(invalid(format!(
                "The {key} package origin filter is not supported: package origin configurations are not stored."
            )));
        }
    }
    Ok(())
}

fn namespace(v: &mut Fields) -> attach::Checked {
    if text(v, "namespace").is_empty() {
        return Err(invalid("The namespace is required for generic packages."));
    }
    Ok(())
}

fn versions(v: &mut Fields) -> attach::Checked {
    namespace(v)?;
    if text(v, "status") == "Deleted" {
        return Err(invalid(
            "Deleted package versions are removed and cannot be listed.",
        ));
    }
    Ok(())
}

fn complete_page() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only complete metadata lists without pagination are supported.",
    )
}

fn read(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let field = |key| text(q.input, key);
    let (domain, repository, format, namespace, name) = (
        field("domain"),
        field("repository"),
        field("format"),
        field("namespace"),
        field("package"),
    );
    let region = &q.call.region;
    let prefix = format!("arn:aws:codeartifact:{region}:{}", q.env.account);
    let repo = format!("{prefix}:repository/{domain}/{repository}");
    let op = q.call.name;
    if op == "ListPackages" {
        q.auth.authorize(&repo)?
    } else {
        q.auth.authorize(&format!(
            "{prefix}:package/{domain}/{repository}/{format}/{namespace}/{name}"
        ))?
    }
    if q.input.contains_key("nextToken") {
        return Err(complete_page().into());
    }
    let limit = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => *n,
        _ => 100,
    };
    let tx = q.db.unchecked_transaction()?;
    match store::read::find_arn(&tx, "codeartifact", &repo) {
        Ok(row)
            if row.region == *region
                && row.kind == "repository"
                && row.parent == domain
                && row.name == repository => {}
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(missing("repository").into());
        }
        Err(e) => return Err(e.into()),
    }
    if op == "ListPackages" {
        let mut stmt = tx.prepare(
            "SELECT format,namespace,name FROM aws_codeartifact_packages
              WHERE repository=?1 AND region=?2 AND domain=?3 AND (?4='' OR format=?4)
              AND substr(namespace,1,length(?5))=?5 AND substr(name,1,length(?6))=?6 ORDER BY id LIMIT ?7",
        )?;
        let mut rows = stmt.query(params![
            repo,
            region,
            domain,
            format,
            namespace,
            field("packagePrefix"),
            limit + 1
        ])?;
        let mut items = vec![];
        while let Some(r) = rows.next()? {
            if items.len() as i64 >= limit {
                return Err(complete_page().into());
            }
            items.push(json!({
                "format":r.get::<_,String>(0)?,
                "namespace": r.get::<_,String>(1)?,
                "package": r.get::<_,String>(2)?
            }))
        }
        return attach::reply(q, &json!({"packages":items}));
    }
    let pkg: i64 = tx
        .query_row(
            "SELECT id
              FROM aws_codeartifact_packages
              WHERE repository=? AND region=? AND domain=? AND format=? AND namespace=? AND name=?",
            params![repo, region, domain, format, namespace, name],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| missing("package"))?;
    if op == "DescribePackage" {
        return attach::reply(
            q,
            &json!({"package":{"format":format,"namespace":namespace,"name":name}}),
        );
    }
    let origin = json!({"originType":"INTERNAL","domainEntryPoint":{"repositoryName":repository}});
    let mut out = json!({"format":format,"namespace":namespace,"package":name});
    if op == "ListPackageVersions" {
        let mut stmt = tx.prepare(
            "SELECT version,revision,status
              FROM aws_codeartifact_versions
              WHERE package=?1 AND (?2='' OR status=?2) AND ?3 IN ('','INTERNAL') ORDER BY id DESC LIMIT ?4",
        )?;
        let mut rows = stmt.query(params![
            pkg,
            field("status"),
            field("originType"),
            limit + 1
        ])?;
        let mut versions = vec![];
        while let Some(r) = rows.next()? {
            if versions.len() as i64 >= limit {
                return Err(complete_page().into());
            }
            versions.push(json!({
                "version":r.get::<_,String>(0)?,
                "revision": r.get::<_,String>(1)?,
                "status": r.get::<_,String>(2)?,
                "origin": origin
            }))
        }
        out["versions"] = Value::Array(versions);
        return attach::reply(q, &out);
    }
    let version = field("packageVersion");
    let (id, revision, status, ms): (i64, String, String, i64) = tx
        .query_row(
            "SELECT id,revision,status,published_ms
              FROM aws_codeartifact_versions
              WHERE package=? AND version=?",
            params![pkg, version],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
        )
        .optional()?
        .ok_or_else(|| missing("package version"))?;
    if op == "DescribePackageVersion" {
        return attach::reply(
            q,
            &json!({
                "packageVersion":{"format":format,
                "namespace": namespace,
                "packageName": name,
                "version": version,
                "publishedTime": timestamp(ms)?,
                "revision": revision,
                "status": status,
                "origin": origin}
            }),
        );
    }
    let mut stmt = tx.prepare(
        "SELECT name,size,md5,sha1,sha256,sha512
          FROM aws_codeartifact_assets
          WHERE version=? AND region=? ORDER BY id LIMIT ?",
    )?;
    let mut rows = stmt.query(params![id, region, limit + 1])?;
    let mut assets = vec![];
    while let Some(r) = rows.next()? {
        if assets.len() as i64 >= limit {
            return Err(complete_page().into());
        }
        assets.push(json!({
            "name":r.get::<_,String>(0)?,
            "size": r.get::<_,i64>(1)?,
            "hashes": {"MD5":r.get::<_,String>(2)?,
            "SHA-1": r.get::<_,String>(3)?,
            "SHA-256": r.get::<_,String>(4)?,
            "SHA-512": r.get::<_,String>(5)?}
        }))
    }
    out["version"] = json!(version);
    out["versionRevision"] = json!(revision);
    out["assets"] = Value::Array(assets);
    attach::reply(q, &out)
}
