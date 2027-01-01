//! AWS CodePipeline between its catalog service and this process: the local
//! roles and objects of its actions, and its work beside the requests.
use crate::Host;
use tenka_sim_aws::buckets::pipeline::{self as buckets, Refused};
use tenka_sim_aws_catalog::{
    attach::{Allows, ObjectFault, PipelineObject, PipelineStore, Platform},
    authorize::internal,
    value::Failure,
};

#[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
pub(super) type Elsewhere<'a> = Option<&'a std::sync::Arc<tenka_sim_hybrid::pipelines::Stock>>;
#[cfg(not(all(feature = "official-aws", not(target_family = "wasm"))))]
pub(super) type Elsewhere<'a> = std::marker::PhantomData<&'a ()>;

/// The native IAM and S3 stores of this process, and the AWS Emulator for those that
/// it owns instead.
pub(super) struct Local<'a>(pub &'a dyn Host, pub Elsewhere<'a>);

/// Answer from the AWS Emulator if it has the roles or the objects.
macro_rules! elsewhere {
    ($local:ident, $part:ident, |$stock:ident| $answer:expr) => {
        #[cfg(all(feature = "official-aws", not(target_family = "wasm")))]
        if let Some($stock) = $local.1.filter(|stock| stock.$part) {
            return $answer;
        }
    };
}

fn fault(refused: Refused) -> ObjectFault {
    match refused {
        Refused::NoBucket => ObjectFault::NoBucket,
        Refused::NoObject => ObjectFault::NoObject,
        Refused::Key => ObjectFault::Key,
        Refused::Full => ObjectFault::Full,
        Refused::Internal => ObjectFault::Failed(internal()),
    }
}

impl PipelineStore for Local<'_> {
    fn role(
        &self,
        tx: &rusqlite::Transaction<'_>,
        pipeline: &str,
        role: &str,
    ) -> std::result::Result<Option<Allows>, Failure> {
        elsewhere!(self, roles, |stock| Ok(stock.role(pipeline, role)));
        let _ = pipeline;
        super::Neighbors(Self(self.0, self.1)).service_role(tx, role, "codepipeline.amazonaws.com")
    }

    fn versioned(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
    ) -> std::result::Result<bool, ObjectFault> {
        elsewhere!(self, objects, |stock| stock.versioned(region, bucket));
        buckets::versioned(tx, region, bucket).map_err(fault)
    }

    fn read(
        &self,
        tx: &rusqlite::Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
    ) -> std::result::Result<PipelineObject, ObjectFault> {
        elsewhere!(self, objects, |stock| stock.read(region, bucket, key));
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
        elsewhere!(self, objects, |stock| stock
            .write(region, bucket, key, data));
        buckets::write(tx, self.0, region, bucket, key, data).map_err(fault)
    }
}

#[cfg(not(target_family = "wasm"))]
pub(crate) use beside::Beside;
#[cfg(not(target_family = "wasm"))]
mod beside;
