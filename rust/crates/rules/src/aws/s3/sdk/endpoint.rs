//! The names of Amazon S3 endpoints.
//! https://docs.aws.amazon.com/AmazonS3/latest/userguide/VirtualHosting.html

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Endpoint<'a> {
    /// The path names the bucket.
    Path,
    Bucket(&'a str),
}

/// `host` is in lower case and has no port. Nothing for any other endpoint, an
/// access point for example, whose path must not be read as a bucket.
pub fn endpoint(host: &str) -> Option<Endpoint<'_>> {
    let host = host.strip_suffix(".amazonaws.com")?;
    // A bucket can contain these letters too, so the last ones count.
    let (at, _) = host.rmatch_indices("s3").find(|(at, _)| {
        let (before, after) = (&host[..*at], &host[at + 2..]);
        (before.is_empty() || before.ends_with('.')) && variant(after)
    })?;
    if at == 0 {
        return Some(Endpoint::Path);
    }
    let bucket = &host[..at - 1];
    let edge = |b: Option<u8>| b.is_some_and(|b| b.is_ascii_lowercase() || b.is_ascii_digit());
    let ok = (3..=63).contains(&bucket.len())
        && edge(bucket.bytes().next())
        && edge(bucket.bytes().last())
        && bucket
            .bytes()
            .all(|b| edge(Some(b)) || matches!(b, b'.' | b'-'));
    ok.then_some(Endpoint::Bucket(bucket))
}

/// What may follow `s3`: `-fips`, `.dualstack` and a Region, each at most once.
fn variant(rest: &str) -> bool {
    let rest = rest.strip_prefix("-fips").unwrap_or(rest);
    let rest = rest.strip_prefix(".dualstack").unwrap_or(rest);
    let Some(region) = rest.strip_prefix(['.', '-']) else {
        return rest.is_empty();
    };
    !region.is_empty()
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_host_names_a_bucket_or_leaves_it_to_the_path() {
        for (host, expected) in [
            ("s3.amazonaws.com", Some(Endpoint::Path)),
            ("s3.ap-northeast-1.amazonaws.com", Some(Endpoint::Path)),
            ("s3-us-west-2.amazonaws.com", Some(Endpoint::Path)),
            (
                "my.data.s3-fips.dualstack.us-east-1.amazonaws.com",
                Some(Endpoint::Bucket("my.data")),
            ),
            ("s3.s3.us-east-1.amazonaws.com", None),
            (
                "logs-s3.s3.us-east-1.amazonaws.com",
                Some(Endpoint::Bucket("logs-s3")),
            ),
            ("p-123.s3-accesspoint.us-east-1.amazonaws.com", None),
            ("ssm.us-east-1.amazonaws.com", None),
            ("s3.example.com", None),
        ] {
            assert_eq!(endpoint(host), expected, "{host}");
        }
    }
}
