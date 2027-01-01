//! AWS IoT Core. Each part lists the sites that it serves.
use std::sync::LazyLock;
use tenka_sim_aws_catalog::attach::Attachment;

pub(super) mod jobs;
mod registry;

const PARTS: &[&[Attachment]] = &[jobs::HOOKS];

pub(super) static HOOKS: LazyLock<Vec<Attachment>> = LazyLock::new(|| PARTS.concat());
