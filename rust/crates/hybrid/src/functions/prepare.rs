//! The bucket and the queue of a region, which carry the requests of its functions.
use super::{
    egress::{Egress, PATIENCE, Replies},
    hosts,
    message::{HOSTS, JUDGED, NAME, Place},
};
use crate::{
    clock::Ctx,
    form::{Form, unescape},
    ports::Functions,
    provision::{IMAGE_HOST, ImageFunction},
    stacks::{at, text_at, xml},
};
use anyhow::{Context, Result, anyhow, bail};
use http::Method;
use regex::Regex;
use serde_json::{Value, json};
use std::{sync::LazyLock, time::Duration};
use tenka_sim_rules::aws::REGIONS;
use tokio::time::Instant;

/// For all steps that prepare something in the emulator.
const DEADLINE: Duration = Duration::from_secs(120);
/// For the last message to the functions.
const FAREWELL: Duration = Duration::from_secs(2);

/// A stored body belongs to one request of one session.
static OBJECT: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("^AROA[A-Z0-9]{8,64}:[A-Za-z0-9_-]{1,64}/[0-9a-f]{32}/(?:request|response)$")
        .expect("the pattern is valid")
});

/// The region of a bucket that carries requests.
fn region_of(bucket: &str) -> Option<&'static str> {
    let rest = bucket.strip_prefix(NAME)?.strip_prefix('-')?;
    let (account, region) = rest.split_once('-')?;
    let whole = account.len() == 12 && account.bytes().all(|byte| byte.is_ascii_digit());
    REGIONS
        .iter()
        .copied()
        .find(|known| whole && *known == region)
}

/// One page of the keys in a bucket and the token of the next one.
fn keys(data: &[u8]) -> Option<(Vec<String>, String)> {
    xml(data, |root| {
        let escaped = text_at(root, "EncodingType") == "url";
        let keys = at(root, "Contents>Key").into_iter().filter_map(|key| {
            let key = key.text().unwrap_or_default();
            // Escaped keys keep the answer valid XML, whatever a function stored.
            if escaped {
                unescape(key)
            } else {
                Some(key.into())
            }
        });
        let keys = keys.collect();
        let known = root.tag_name().name() == "ListBucketResult";
        known.then(|| (keys, text_at(root, "NextContinuationToken")))
    })
    .ok()
    .flatten()
}

impl Egress {
    /// Stops the workers and tells the functions that nobody answers.
    pub fn close(&self) {
        self.stop.send_replace(true);
        self.crew.wait();
        let ctx = Ctx::lasting(FAREWELL);
        let regions = self.state().regions.clone();
        for region in regions {
            let _ = self.object(&ctx, &region, Method::PUT, HOSTS, Some(b"[]".to_vec()));
        }
    }

    /// Serves the functions of earlier stacks. Their regions have a bucket.
    pub(super) fn resume(&self) {
        while !self.resumed() {
            if self.ctx.pause(Duration::from_secs(2)).is_err() {
                return;
            }
        }
    }

    fn resumed(&self) -> bool {
        let ctx = self.ctx.within(DEADLINE);
        let list = self.emulator.rest(
            &ctx,
            "us-east-1",
            "s3",
            Method::GET,
            "/",
            Form::default(),
            None,
        );
        let Ok((data, 200)) = list else { return false };
        let names = xml(&data, |root| {
            let buckets = at(root, "Buckets>Bucket>Name").into_iter();
            let names = buckets.filter_map(|name| region_of(name.text()?)).collect();
            (root.tag_name().name() == "ListAllMyBucketsResult").then_some(names)
        });
        let Ok(Some(regions)) = names else {
            return false;
        };
        let regions: Vec<_> = regions;
        // A region that fails does not hold the others back.
        let failed = regions
            .into_iter()
            .filter(|region| self.prepare(&ctx, region).is_err());
        failed.count() == 0
    }

    /// Who this simulator is for the emulator.
    fn place(&self, ctx: &Ctx, region: &str) -> Option<Place> {
        let form = Form::of([("Action", "GetCallerIdentity"), ("Version", "2011-06-15")]);
        let (data, status) = self.emulator.query(ctx, region, "sts", &form).ok()?;
        let place = xml(&data, |root| Place {
            account: text_at(root, "GetCallerIdentityResult>Account"),
            operator: text_at(root, "GetCallerIdentityResult>Arn"),
        })
        .ok()?;
        let account = &place.account;
        let whole = account.len() == 12 && account.bytes().all(|byte| byte.is_ascii_digit());
        (status == 200 && whole && !place.operator.is_empty()).then_some(place)
    }

    /// Prepares the bucket and the queue of a region, and starts its worker. Every step
    /// can be repeated, so that a new emulator gets them too.
    fn prepare(&self, ctx: &Ctx, region: &str) -> Result<()> {
        let failed = |what: &str| {
            anyhow!(
                "cannot prepare the {what} for the requests of Lambda functions in the AWS Emulator"
            )
        };
        let _one = self
            .preparing
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        let known = self.state().place.clone();
        let place = match known {
            Some(place) => place,
            None => {
                let place = self.place(ctx, region).ok_or_else(|| failed("account"))?;
                self.state().place.insert(place).clone()
            }
        };
        let s3 = |query: Form, body: Option<Vec<u8>>| {
            let path = place.bucket(region);
            self.emulator
                .rest(ctx, region, "s3", Method::PUT, &path, query, body)
                .map_or(0, |(_, status)| status)
        };
        let location = (region != "us-east-1").then(|| {
            format!(r#"<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>{region}</LocationConstraint></CreateBucketConfiguration>"#).into_bytes()
        });
        let (bucket_policy, queue_policy) = place.policies(region);
        if !matches!(s3(Form::default(), location), 200 | 409) {
            return Err(failed("bucket"));
        }
        let policy = s3(Form::of([("policy", "")]), Some(bucket_policy.into_bytes()));
        if !(1..300).contains(&policy) {
            return Err(failed("bucket policy"));
        }
        let queue = self
            .create_queue(ctx, region, &json!({"QueueName": NAME}))
            .map_err(|_| failed("queue"))?;
        // The emulator drops a request that nobody received while the function waited.
        let attributes = json!({"QueueUrl": queue, "Attributes": {"Policy": queue_policy,
            "MessageRetentionPeriod": PATIENCE.as_secs().to_string()}});
        self.sqs(ctx, region, "SetQueueAttributes", &attributes)
            .map_err(|_| failed("queue policy"))?;
        let fresh = !self.state().regions.contains(region);
        if fresh {
            self.sweep(ctx, region, &place)
                .map_err(|_| failed("bucket"))?;
            let prefix = json!({"QueueNamePrefix": format!("{NAME}-")});
            let old = self
                .sqs(ctx, region, "ListQueues", &prefix)
                .map_err(|_| failed("queue"))?;
            let mut state = self.state();
            for url in old["QueueUrls"].as_array().into_iter().flatten() {
                let url = url.as_str().unwrap_or_default().to_owned();
                let queue = Replies {
                    region: region.into(),
                    url: url.clone(),
                    used: Instant::now(),
                };
                state.replies.insert(url, queue);
            }
        }
        let listed = Value::from_iter(self.listed()).to_string().into_bytes();
        self.object(ctx, region, Method::PUT, HOSTS, Some(listed))
            .map_err(|_| failed("list of hosts"))?;
        if fresh && let Some(me) = self.myself() {
            self.state().regions.insert(region.into());
            let region = region.to_owned();
            self.crew
                .start("function-requests", move || me.serve(region, queue));
        }
        Ok(())
    }

    /// The names whose requests the layer hands to Tenka.
    fn listed(&self) -> std::collections::BTreeSet<String> {
        let services = self.calls.services().iter().flat_map(|service| {
            REGIONS
                .iter()
                .map(move |region| format!("{service}.{region}.amazonaws.com"))
        });
        let images = self.images.is_some().then(|| IMAGE_HOST.to_owned());
        let judged = self.conditions.is_some().then(|| JUDGED.to_owned());
        hosts::listed(&self.hosts, services.chain(images).chain(judged))
    }

    /// Deletes the bodies that an earlier process left behind. They can hold
    /// credentials. A function chooses the keys in its folder, so only a key that this
    /// protocol uses becomes part of a request of the operator.
    fn sweep(&self, ctx: &Ctx, region: &str, place: &Place) -> Result<()> {
        let mut query = Form::of([("list-type", "2"), ("encoding-type", "url")]);
        let bucket = place.bucket(region);
        loop {
            let (data, status) =
                self.emulator
                    .rest(ctx, region, "s3", Method::GET, &bucket, query.clone(), None)?;
            let Some((keys, next)) = keys(&data).filter(|_| status == 200) else {
                bail!("cannot list old requests");
            };
            for key in keys.iter().filter(|key| OBJECT.is_match(key)) {
                self.object(ctx, region, Method::DELETE, key, None)?;
            }
            if next.is_empty() {
                return Ok(());
            }
            if next == query.get("continuation-token") {
                bail!("the list of old requests does not end");
            }
            query.set("continuation-token", next);
        }
    }
}

impl Functions for Egress {
    fn open(&self, ctx: &Ctx, region: &str) -> Result<()> {
        self.prepare(ctx, region)
    }

    fn runs_images(&self) -> bool {
        self.images.is_some()
    }

    fn find_images(
        &self,
        ctx: &Ctx,
        _: &str,
        account: &str,
        functions: &mut [ImageFunction],
    ) -> Result<()> {
        if functions.is_empty() {
            return Ok(());
        }
        // Nobody asks for images that this simulator does not run.
        let images = self.images.as_ref();
        let images = images.context("no container engine runs the images of functions")?;
        for function in functions {
            images.prepare(ctx, account, function)?;
        }
        Ok(())
    }
}
