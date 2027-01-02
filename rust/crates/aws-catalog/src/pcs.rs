//! PCS inventory summaries use the simulator clock, without writing settled rows.
use crate::{
    attach::{Attachment, Hook, Input, generic},
    dispatch::{Context, Fields},
    lookup::Lookup,
    project::{Hooks, Projection},
    raw::Raw,
    references::Result,
    store::Row,
    value::{Failure, stamp},
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("pcs.ListClusters", Hook::Handle(list)),
    ("pcs.ListComputeNodeGroups", Hook::Handle(list)),
    ("pcs.ListQueues", Hook::Handle(list)),
];

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut clock = Clock(q.env.now);
    let mut view = Projection {
        call: q.call,
        hooks: &mut clock,
    };
    generic(q, input, &mut view)
}

struct Clock(OffsetDateTime);
impl Hooks for Clock {
    fn pcs_effective(&mut self, _: &Context<'_>, row: &Row) -> std::result::Result<Row, Failure> {
        let mut r = row.clone();
        if let Ok(created) =
            OffsetDateTime::parse(crate::attach::text(&r.document, "createdAt"), &Rfc3339)
            && let Some(at) = created.checked_add(Duration::seconds(2))
            && self.0 >= at
        {
            r.document
                .insert("status".into(), Raw::String("ACTIVE".into()));
            r.document
                .insert("modifiedAt".into(), Raw::String(stamp::format(at)));
        }
        Ok(r)
    }
}
