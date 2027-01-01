//! AWS CodePipeline between its catalog service and this process: the local
//! roles and objects of its actions, and its work beside the requests.
use tenka_sim_aws::buckets::pipeline::{self as buckets, Refused};
use tenka_sim_aws_catalog::{
    attach::{Allows, ObjectFault, PipelineObject, PipelineStore, Platform},
    authorize::internal,
    value::Failure,
};

fn fault(refused: Refused) -> ObjectFault {
    match refused {
        Refused::NoBucket => ObjectFault::NoBucket,
        Refused::NoObject => ObjectFault::NoObject,
        Refused::Key => ObjectFault::Key,
        Refused::Full => ObjectFault::Full,
        Refused::Internal => ObjectFault::Failed(internal()),
    }
}

/// The native IAM and S3 stores of this process.
impl PipelineStore for super::Neighbors<'_> {
    fn role(
        &self,
        tx: &rusqlite::Transaction<'_>,
        _pipeline: &str,
        role: &str,
    ) -> std::result::Result<Option<Allows>, Failure> {
        self.service_role(tx, role, "codepipeline.amazonaws.com")
    }

    fn versioned(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
    ) -> std::result::Result<bool, ObjectFault> {
        buckets::versioned(tx, region, bucket).map_err(fault)
    }

    fn read(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
    ) -> std::result::Result<PipelineObject, ObjectFault> {
        let object = buckets::read(tx, region, bucket, key).map_err(fault)?;
        Ok(PipelineObject {
            data: object.data,
            version: object.version,
            etag: object.etag,
            modified: object.modified,
        })
    }

    fn write(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> std::result::Result<(), ObjectFault> {
        buckets::write(tx, self.0, region, bucket, key, data).map_err(fault)
    }
}

#[cfg(not(target_family = "wasm"))]
pub(crate) use beside::Beside;
#[cfg(not(target_family = "wasm"))]
mod beside;
