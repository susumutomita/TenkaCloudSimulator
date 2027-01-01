//! Stores the files of a deployment and removes the ones that it leaves.
#![expect(
    clippy::disallowed_methods,
    reason = "a deployment sends several requests at a time on native threads that may block"
)]
use super::{DEPLOYS, Deployment, Left, UNSUPPORTED_KEY, alive, keeps_files, told};
use crate::{
    channel::request::CustomRequest,
    clock::Ctx,
    emulator::dot_segment,
    failure::unanswered,
    provision::{
        self,
        deployment::{MAX_DEPLOYMENT, MAX_KEY, each},
        new_fault,
    },
    roles::SIMULATED_RESOURCES,
};
use anyhow::{Result, bail};
use http::{HeaderMap, HeaderName, HeaderValue, Method};
use std::{
    collections::BTreeMap,
    sync::{Mutex, PoisonError},
    thread,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const UPLOADS: usize = 8;
const BUCKET: &str = "DestinationBucketName";

type Files = BTreeMap<String, Vec<u8>>;

pub fn object_arn(bucket: &str, key: &str) -> String {
    format!("arn:aws:s3:::{bucket}/{key}")
}

impl Deployment<'_> {
    /// Stores the new files and removes the others at the destination. A place belongs
    /// to the deployment that stored files there last, so both happen before anybody
    /// else stores a file. The result is the version of each file. The sources and
    /// their files can each fill 512 MiB, which is another reason why one deployment at
    /// a time does this.
    pub fn replace(&self, ctx: &Ctx) -> Result<BTreeMap<String, String>> {
        let _place = self.copying.write(ctx)?;
        let files = self.files(ctx)?;
        let uploaded = self.upload(ctx, &files)?;
        if self.wanted.prune {
            let bucket = &self.wanted.destination_bucket_name;
            let objects = self.list(ctx, bucket, &self.wanted.prefix())?;
            let stale = self.wanted.stale(&alive(ctx), &objects, &files);
            self.remove(ctx, bucket, &stale.map_err(told)?)?;
        }
        Ok(uploaded)
    }

    /// Removes the objects at a place, unless something says that they stay. The
    /// deployment stores nothing there now, so another one can have taken the place
    /// over since. If a tag or a newer file shows that, everything stays. Nobody else
    /// stores or removes files between that decision and the last request.
    pub fn vacate(&self, ctx: &Ctx, request: &CustomRequest, left: Option<Left>) -> Result<()> {
        let Some(Left { place: old, stay }) = left else {
            return Ok(());
        };
        if let Some(reason) = stay {
            keeps_files(request, reason);
            return Ok(());
        }
        let _place = self.copying.write(ctx)?;
        let bucket = old.destination_bucket_name.as_str();
        let mut taken = self.tagged(ctx, &old)?;
        let mut objects = Vec::new();
        if !taken {
            objects = self.list(ctx, bucket, &old.prefix())?;
        }
        let mut keys = Vec::with_capacity(objects.len());
        each(&alive(ctx), objects, |object| {
            let stored = OffsetDateTime::parse(&object.last_modified, &Rfc3339).map_err(|_| {
                let kind = "the list has an object without a valid time";
                new_fault("s3:ListBucket", BUCKET, kind)
            })?;
            taken |= stored >= self.since;
            keys.push(object.key);
            Ok(())
        })
        .map_err(told)?;
        if taken {
            let reason =
                "a tag of the bucket or a newer file shows that another deployment uses it";
            keeps_files(request, reason);
            return Ok(());
        }
        self.remove(ctx, bucket, &keys)
    }

    /// Reads the sources and returns the files to upload. Before the first change of a
    /// bucket, it refuses a key and metadata that no upload can have.
    fn files(&self, ctx: &Ctx) -> Result<Files> {
        self.wanted.headers("").map_err(told)?;
        let prefix = self.wanted.prefix();
        let fault = |field: &'static str, kind: &'static str| new_fault(DEPLOYS, field, kind);
        if dot_segment(&prefix) {
            bail!(fault("DestinationBucketKeyPrefix", UNSUPPORTED_KEY));
        }
        let sources = self.sources(ctx)?;
        let files = self.wanted.files(&alive(ctx), &sources).map_err(told)?;
        each(&alive(ctx), files.keys(), |name| {
            if dot_segment(name) {
                return Err(fault("SourceObjectKeys", UNSUPPORTED_KEY).into());
            }
            if prefix.len() + name.len() > MAX_KEY {
                let kind = "the key of a file is longer than 1024 bytes";
                return Err(fault("DestinationBucketKeyPrefix", kind).into());
            }
            Ok(())
        })
        .map_err(told)?;
        Ok(files)
    }

    fn headers(&self, name: &str) -> Result<HeaderMap> {
        let mut headers = HeaderMap::new();
        for (key, value) in self.wanted.headers(name).map_err(told)? {
            headers.insert(
                HeaderName::from_bytes(key.as_bytes())?,
                HeaderValue::from_bytes(value.as_bytes())?,
            );
        }
        Ok(headers)
    }

    /// Stores the files. The result is the version of each one.
    fn upload(&self, ctx: &Ctx, files: &Files) -> Result<BTreeMap<String, String>> {
        let bucket = self.wanted.destination_bucket_name.as_str();
        let prefix = self.wanted.prefix();
        let files: Vec<_> = files.iter().collect();
        let keys: Vec<_> = files
            .iter()
            .map(|(name, _)| format!("{prefix}{name}"))
            .collect();
        let mut actions = vec!["s3:PutObject"];
        if self.headers("")?.contains_key("x-amz-acl") {
            actions.push("s3:PutObjectAcl");
        }
        let uploaded = Mutex::new(BTreeMap::new());
        self.batches(ctx, bucket, &keys, &actions, |i| {
            let (name, data) = files[i];
            let headers = self.headers(name)?;
            let (headers, _, status) =
                self.s3(ctx, Method::PUT, bucket, &keys[i], headers, data.clone());
            if status != 200 {
                bail!(unanswered("s3:PutObject", BUCKET, status));
            }
            let mut uploaded = uploaded.lock().unwrap_or_else(PoisonError::into_inner);
            uploaded.insert(name.clone(), version(&headers));
            Ok(())
        })?;
        Ok(uploaded
            .into_inner()
            .unwrap_or_else(PoisonError::into_inner))
    }

    /// The version of the destination object that has the name of each source. An
    /// object that this deployment did not write can be there too.
    pub fn versions(&self, ctx: &Ctx, uploaded: &BTreeMap<String, String>) -> Result<Vec<String>> {
        let bucket = self.wanted.destination_bucket_name.as_str();
        let one = |source: &String| -> Result<String> {
            let name = base(source);
            if let Some(version) = uploaded.get(name) {
                return Ok(version.clone());
            }
            let key = format!("{}{name}", self.wanted.prefix());
            self.allowed(ctx, "s3:GetObject", BUCKET, &[object_arn(bucket, &key)])?;
            let empty = HeaderMap::new();
            match self.s3(ctx, Method::HEAD, bucket, &key, empty, Vec::new()) {
                (headers, _, 200) => Ok(version(&headers)),
                (_, _, 404) => Ok(String::new()),
                (_, _, status) => bail!(unanswered("s3:GetObject", BUCKET, status)),
            }
        };
        self.wanted.source_object_keys.iter().map(one).collect()
    }

    /// Reads the archives. They share one limit.
    fn sources(&self, ctx: &Ctx) -> Result<Vec<Vec<u8>>> {
        const FIELD: &str = "SourceObjectKeys";
        let mut budget = usize::try_from(MAX_DEPLOYMENT)?;
        let pairs = self
            .wanted
            .source_bucket_names
            .iter()
            .zip(&self.wanted.source_object_keys);
        pairs
            .map(|(bucket, key)| {
                self.allowed(ctx, "s3:GetObject", FIELD, &[object_arn(bucket, key)])?;
                let Ok((data, status)) = self.read_object(ctx, bucket, key, budget) else {
                    let kind =
                        "the AWS Emulator gave no usable answer, or the sources exceed 512 MiB";
                    bail!(new_fault("s3:GetObject", FIELD, kind));
                };
                if status != 200 {
                    bail!(unanswered("s3:GetObject", FIELD, status));
                }
                budget -= data.len();
                Ok(data)
            })
            .collect()
    }

    fn remove(&self, ctx: &Ctx, bucket: &str, keys: &[String]) -> Result<()> {
        self.batches(ctx, bucket, keys, &["s3:DeleteObject"], |i| {
            let empty = HeaderMap::new();
            let (_, _, status) = self.s3(ctx, Method::DELETE, bucket, &keys[i], empty, Vec::new());
            if status != 204 {
                bail!(unanswered("s3:DeleteObject", BUCKET, status));
            }
            Ok(())
        })
    }

    /// Runs `work` for the index of each key. The role is asked about a batch directly
    /// before the requests of that batch.
    fn batches(
        &self,
        ctx: &Ctx,
        bucket: &str,
        keys: &[String],
        actions: &[&'static str],
        work: impl Fn(usize) -> Result<()> + Sync,
    ) -> Result<()> {
        each(&alive(ctx), keys, |key| {
            if dot_segment(key) {
                return Err(new_fault(actions[0], BUCKET, UNSUPPORTED_KEY).into());
            }
            provision::Result::Ok(())
        })
        .map_err(told)?;
        for (batch, first) in keys
            .chunks(SIMULATED_RESOURCES)
            .zip((0..).step_by(SIMULATED_RESOURCES))
        {
            let targets: Vec<_> = batch.iter().map(|key| object_arn(bucket, key)).collect();
            for action in actions {
                self.allowed(ctx, action, BUCKET, &targets)?;
            }
            parallel(ctx, first..first + batch.len(), &work)?;
        }
        Ok(())
    }
}

fn version(headers: &HeaderMap) -> String {
    let value = headers.get("x-amz-version-id");
    let text = value.and_then(|value| value.to_str().ok());
    text.unwrap_or_default().into()
}

/// The last part of a key, as Go's path.Base finds it.
fn base(key: &str) -> &str {
    let key = key.trim_end_matches('/');
    key.rsplit('/').next().unwrap_or(key)
}

/// Runs `work` for each index and returns the first error. It then hands out no further
/// work, but a request that is under way gets its answer: the emulator can still carry
/// it out when somebody else uses the place.
fn parallel(
    ctx: &Ctx,
    all: std::ops::Range<usize>,
    work: &(impl Fn(usize) -> Result<()> + Sync),
) -> Result<()> {
    let count = all.len().min(UPLOADS);
    let state = Mutex::new((all, None));
    let lock = || state.lock().unwrap_or_else(PoisonError::into_inner);
    let next = || {
        let mut state = lock();
        if state.1.is_none() && !ctx.ended() {
            state.0.next()
        } else {
            None
        }
    };
    thread::scope(|scope| {
        for _ in 0..count {
            scope.spawn(|| {
                while let Some(i) = next() {
                    if let Err(error) = work(i) {
                        lock().1.get_or_insert(error);
                    }
                }
            });
        }
    });
    ctx.check()?;
    let failed = lock().1.take();
    failed.map_or(Ok(()), Err)
}

#[cfg(test)]
mod tests {
    use super::*;
    use anyhow::anyhow;
    use std::{
        sync::atomic::{AtomicUsize, Ordering},
        time::Duration,
    };

    #[test]
    fn the_first_failure_ends_the_work_and_is_the_result() {
        let ctx = Ctx::lasting(Duration::from_secs(60));
        let done = AtomicUsize::new(0);
        let count = |_| {
            done.fetch_add(1, Ordering::SeqCst);
            Ok(())
        };
        parallel(&ctx, 50..150, &count).unwrap();
        assert_eq!(done.load(Ordering::SeqCst), 100);
        let failing = |i| {
            count(i)?;
            if i == 20 {
                Err(anyhow!("twenty"))
            } else {
                Ok(())
            }
        };
        done.store(0, Ordering::SeqCst);
        let error = parallel(&ctx, 0..1_000_000, &failing).unwrap_err();
        assert_eq!(error.to_string(), "twenty");
        assert!(done.load(Ordering::SeqCst) < 1_000_000);
    }
}
