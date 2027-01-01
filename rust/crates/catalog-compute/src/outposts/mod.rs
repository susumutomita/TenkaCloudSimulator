//! AWS Outposts: sites and Outposts as stored records. The catalog itself
//! creates, reads, changes and deletes them. The functions here add the
//! addresses and rack properties of a site, the filtered lists with the
//! official NextToken form, and the link between an Outpost and its site.
mod list;
#[cfg(test)]
mod tests;

use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, fault, missing, text},
    authorize::Checks,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, read, write},
    value::project,
};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "outposts.CreateSite.authorizeResource",
        Hook::Target(any_site),
    ),
    (
        "outposts.CreateOutpost.authorizeResource",
        Hook::Target(site_arn),
    ),
    (
        "outposts.Resources.site.initDocument",
        Hook::Document(derive_address),
    ),
    (
        "outposts.Resources.outpost.checkCreate",
        Hook::Stored(resolve_site),
    ),
    ("outposts.DeleteSite.checkDelete", Hook::Stored(unused)),
    ("outposts.GetSiteAddress.handle", Hook::Handle(address)),
    ("outposts.UpdateSiteAddress.handle", Hook::Handle(move_site)),
    (
        "outposts.UpdateSiteRackPhysicalProperties.handle",
        Hook::Handle(rack),
    ),
    ("outposts.ListSites.handle", Hook::Handle(list::run)),
    ("outposts.ListOutposts.handle", Hook::Handle(list::run)),
    ("outposts.ListAssets.handle", Hook::Handle(assets)),
    ("outposts.ListAssetInstances.handle", Hook::Handle(assets)),
];

const RACK: &str = "RackPhysicalProperties";

/// The service authorization reference lists no resource type for CreateSite.
fn any_site(_: &Checks<'_>, _: &str) -> String {
    "*".into()
}

/// The site that a request names, by ID or by ARN. An ARN is authorized as it
/// was sent, so a request cannot learn whether the site of another account or
/// Region exists.
fn site_arn(checks: &Checks<'_>, outpost: &str) -> String {
    named_site(text(checks.input(), "SiteId"), outpost)
}

fn named_site(site: &str, outpost: &str) -> String {
    if site.starts_with("arn:") {
        return site.into();
    }
    let scope = outpost.split(":outpost/").next().unwrap_or_default();
    format!("{scope}:site/{site}")
}

/// A site reports three members of its operating address, and none of them
/// without that address.
fn derive_address(document: &mut Fields) {
    let address = match document.get("OperatingAddress") {
        Some(Raw::Object(address)) => address.clone(),
        _ => Fields::new(),
    };
    for (member, source) in [
        ("OperatingAddressCountryCode", "CountryCode"),
        ("OperatingAddressStateOrRegion", "StateOrRegion"),
        ("OperatingAddressCity", "City"),
    ] {
        match address.get(source) {
            Some(value) => document.insert(member.into(), value.clone()),
            None => document.remove(member),
        };
    }
}

/// A new Outpost records the ID and the ARN of a site of its Region.
fn resolve_site(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    outpost: &mut Row,
) -> Result<()> {
    let given = text(&outpost.document, "SiteId").to_owned();
    let id = given.rsplit('/').next().unwrap_or_default();
    let site = match read::find_identity(tx, &outpost.service, &outpost.region, "site", "", id) {
        Ok(site) => site,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(missing(format!("The site {given} does not exist.")).into());
        }
        Err(error) => return Err(error.into()),
    };
    if given != id && given != site.arn {
        return Err(missing(format!("The site {given} does not exist.")).into());
    }
    for (member, value) in [("SiteId", site.id), ("SiteArn", site.arn)] {
        outpost.document.insert(member.into(), Raw::String(value));
    }
    Ok(())
}

fn unused(_: &mut Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, site: &mut Row) -> Result<()> {
    let outposts = read::list(tx, &site.service, &site.region, "outpost", "")?;
    let Some(outpost) = outposts
        .iter()
        .find(|outpost| text(&outpost.document, "SiteId") == site.id)
    else {
        return Ok(());
    };
    let message = format!(
        "The site {} is still used by the Outpost {}.",
        site.id, outpost.id
    );
    let mut refusal = fault("conflict", "", message);
    refusal.fields = Fields::from([
        ("ResourceId".into(), Raw::String(outpost.id.clone())),
        ("ResourceType".into(), Raw::String("OUTPOST".into())),
    ]);
    Err(refusal.into())
}

/// The member that stores the whole address of an official AddressType.
fn address_key(kind: &str) -> &'static str {
    match kind {
        "SHIPPING_ADDRESS" => "ShippingAddress",
        _ => "OperatingAddress",
    }
}

fn site(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Row> {
    let resource = attach::resource(q, "site")?;
    Ok(q.lookup(resource)?.0)
}

fn store(q: &Lookup<'_, '_, '_, '_>, row: &Row) -> Result<()> {
    let tx = mutation::begin(q.call.request, q.db)?;
    write::update_row(&tx, row)?;
    mutation::commit(q.call.request, tx)?;
    Ok(())
}

fn address_output(q: &Lookup<'_, '_, '_, '_>, address: &Raw) -> Fields {
    let kind = text(q.input, "AddressType").to_owned();
    let mut out = Fields::from([("AddressType".into(), Raw::String(kind))]);
    if let Some(address) = project(q.call.service.model(), "Address", address, 0) {
        out.insert("Address".into(), address);
    }
    out
}

fn address(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let site = site(q)?;
    let kind = text(q.input, "AddressType");
    let Some(address @ Raw::Object(_)) = site.document.get(address_key(kind)) else {
        return Err(missing(format!("The site {} has no stored {kind}.", site.id)).into());
    };
    let mut out = address_output(q, address);
    out.insert("SiteId".into(), Raw::String(site.id));
    Ok(out)
}

fn move_site(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut site = site(q)?;
    let address = q.input.get("Address").cloned().unwrap_or(Raw::Null);
    let key = address_key(text(q.input, "AddressType"));
    site.document.insert(key.into(), address.clone());
    derive_address(&mut site.document);
    store(q, &site)?;
    Ok(address_output(q, &address))
}

/// Only the properties that were sent change.
fn rack(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, out: &mut Projection<'_, '_>) -> Result<Fields> {
    let mut site = site(q)?;
    let mut properties = match site.document.remove(RACK) {
        Some(Raw::Object(properties)) => properties,
        _ => Fields::new(),
    };
    properties.extend(
        q.input
            .iter()
            .filter(|(member, _)| *member != "SiteId")
            .map(|(member, value)| (member.clone(), value.clone())),
    );
    site.document.insert(RACK.into(), Raw::Object(properties));
    store(q, &site)?;
    let mut output = out.output(&site)?;
    output.retain(|member, _| member == "Site");
    Ok(output)
}

/// No hardware is ever installed and no instance runs on an Outpost, so the
/// inventory of every stored one is empty. These lists give no NextToken and
/// accept none.
fn assets(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let resource = attach::resource(q, "outpost")?;
    q.lookup(resource)?;
    if q.input.contains_key("NextToken") {
        return Err(list::bad_token().into());
    }
    let member = match q.call.name {
        "ListAssets" => "Assets",
        _ => "AssetInstances",
    };
    Ok(Fields::from([(member.into(), Raw::Array(Vec::new()))]))
}
