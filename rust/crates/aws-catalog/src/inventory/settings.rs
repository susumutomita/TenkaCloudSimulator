//! Local settings only. Leave purchase, contact, connection, and delivery workflows unavailable.
use super::*;
use attach::{fault, generic};

pub(crate) const BUNDLES: &[Attachment] = &[
    (
        "appfabric.CreateAppBundle.check",
        Hook::Check(|fields| {
            if fields.contains_key("customerManagedKeyIdentifier") {
                return Err(fault(
                    "unimplemented",
                    "",
                    "Only locally managed bundles are supported.",
                ));
            }
            Ok(())
        }),
    ),
    // The ordinary delete transaction rejects bundles with dependent rows.
    ("appfabric.DeleteAppBundle", Hook::Handle(generic)),
];

pub(crate) const HEALTH: &[Attachment] = &[
    ("connecthealth.ListDomains", Hook::Handle(generic)),
    ("connecthealth.GetDomain", Hook::Handle(generic)),
    ("connecthealth.TagResource", Hook::Handle(domain_tags)),
    ("connecthealth.UntagResource", Hook::Handle(domain_tags)),
    (
        "connecthealth.ListTagsForResource",
        Hook::Handle(domain_tags),
    ),
    // The generated subscription declarations retain AuthorizeChain and AuthorizeParent.
    ("connecthealth.GetSubscription", Hook::Handle(generic)),
    ("connecthealth.ListSubscriptions", Hook::Handle(generic)),
];

fn domain_tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    if text(q.input, "resourceArn")
        .split_once(":domain/")
        .is_some_and(|(_, below)| below.contains('/'))
    {
        return Err(Failure::from(crate::raw::Fault::invalid(
            "resourceArn: only a domain has tags.",
        ))
        .into());
    }
    generic(q, input, out)
}

fn station_tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let arn = text(q.input, "resourceArn");
    let Some((_, resource)) = arn
        .split_once(":config/tracking/")
        .or_else(|| arn.split_once(":mission-profile/"))
    else {
        return Err(fault(
            "unimplemented",
            "",
            "Only local tracking preferences and mission profiles support tags.",
        )
        .into());
    };
    if resource.is_empty() || resource.contains('/') {
        return Err(fault(
            "unimplemented",
            "",
            "Unsupported Ground Station tag target.",
        )
        .into());
    }
    generic(q, input, out)
}

pub(crate) const STATION: &[Attachment] = &[
    ("groundstation.TagResource", Hook::Handle(station_tags)),
    ("groundstation.UntagResource", Hook::Handle(station_tags)),
    (
        "groundstation.ListTagsForResource",
        Hook::Handle(station_tags),
    ),
];
