//! The objects of the emulator that hold the sources of builds.
use super::Delegated;
use crate::{emulator::Call, sign::header};
use http::Method;
use rusqlite::Transaction;
use std::time::Duration;
use tenka_sim_aws_catalog::value::Failure;
use tenka_sim_catalog_compute::codebuild::ports::{Caller, Sources};
use tenka_sim_rules::aws::codebuild::source::WORKER;

const WAIT: Duration = Duration::from_secs(5);

impl Sources for Delegated {
    fn object(
        &self,
        caller: Caller<'_>,
        tx: &Transaction<'_>,
        role: &str,
        bucket: &str,
        key: &str,
    ) -> Result<Option<Vec<u8>>, Failure> {
        if !tenka_sim_rules::aws::codepipeline::object_key(key) {
            return Ok(None);
        }
        let Some(allows) = caller.policy(tx, role)? else {
            return Ok(None);
        };
        if !allows("s3:GetObject", &format!("arn:aws:s3:::{bucket}/{key}"))
            || !(self.natives.operator)(caller.extensions, caller.region)
        {
            return Ok(None);
        }
        let path = format!("/{bucket}/{key}");
        let call = Call::new(caller.region, "s3", Method::GET, &path);
        let signer = self.emulator.operator();
        let Ok(reply) = self.emulator.call_as(&self.ctx(WAIT), signer, call) else {
            return Ok(None);
        };
        let home = header(reply.headers(), "x-amz-bucket-region");
        let usable = reply.status() == 200
            && reply.body().len() as u64 <= WORKER.archive as u64
            && (home.is_empty() || home == caller.region);
        Ok(usable.then(|| reply.into_body()))
    }
}
