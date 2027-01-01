//! Domain inventory and local repository settings.
use crate::{
    attach::{self, Attachment, Checked, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "codeartifact.CreateRepository.check",
        Hook::Check(upstreams),
    ),
    (
        "codeartifact.UpdateRepository.check",
        Hook::Check(upstreams),
    ),
    ("codeartifact.DescribeDomain.handle", Hook::Handle(describe)),
];

fn upstreams(input: &mut Fields) -> Checked {
    if matches!(input.get("upstreams"), Some(Raw::Array(items)) if !items.is_empty()) {
        return Err(attach::refuse(
            "ValidationException",
            "Upstream repositories are not resolved by the simulator.",
        ));
    }
    Ok(())
}

fn describe(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    attach::only(q, &[])?;
    let (mut domain, _) = q.lookup(attach::resource(q, "domain")?)?;
    let bytes: i64 =
        q.db.query_row(
            "SELECT coalesce(sum(a.size),0) FROM aws_codeartifact_assets a
         JOIN aws_codeartifact_versions v ON v.id=a.version
         JOIN aws_codeartifact_packages p ON p.id=v.package
         WHERE p.region=? AND p.domain=?",
            [&domain.region, &domain.name],
            |r| r.get(0),
        )
        .map_err(crate::store::Error::from)?;
    let count: i64 =
        q.db.query_row(
            "SELECT count(*) FROM aws_catalog_resources
         WHERE service=? AND region=? AND kind='repository' AND parent=?",
            [&domain.service, &domain.region, &domain.id],
            |r| r.get(0),
        )
        .map_err(crate::store::Error::from)?;
    for (field, value) in [("assetSizeBytes", bytes), ("repositoryCount", count)] {
        domain
            .document
            .insert(field.into(), Raw::Number(value.to_string()));
    }
    Ok(out.output(&domain)?)
}

#[test]
fn local_repositories_only() {
    let mut input = crate::raw::json_object(br#"{"upstreams":[]}"#).unwrap();
    upstreams(&mut input).unwrap();
    let mut input =
        crate::raw::json_object(br#"{"upstreams":[{"repositoryName":"other"}]}"#).unwrap();
    assert!(upstreams(&mut input).is_err());
}
