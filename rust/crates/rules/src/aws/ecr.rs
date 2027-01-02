//! Amazon ECR: the names, limits and manifests of the image registry.
//! The registry serves the part of the OCI Distribution API that docker push
//! and docker pull use: https://github.com/opencontainers/distribution-spec
use alloc::{
    format,
    string::{String, ToString},
    vec::Vec,
};
use serde::Deserialize;

pub const TARGET: &str = "AmazonEC2ContainerRegistry_V20150921.";

/// A layer is stored in parts of this size.
pub const PART: usize = 1 << 20;
pub const STORED_BYTES: i64 = 4 << 30;
/// Without a state file.
pub const MEMORY_BYTES: i64 = 512 << 20;
pub const MANIFEST_BYTES: usize = 4 << 20;
/// Per repository.
pub const IMAGES: i64 = 1000;
/// That have not ended.
pub const UPLOADS: i64 = 100;
pub const UPLOAD_LIFE_MS: i64 = 24 * 60 * 60 * 1000;
/// For the next part of a body.
pub const IDLE_SECONDS: u64 = 60;

/// A password holds a public selector and a secret, both in hexadecimal.
pub const SELECTOR: usize = 32;
pub const SECRET: usize = 64;
pub const PASSWORDS: usize = 1000;

pub const DOCKER_IMAGE: &str = "application/vnd.docker.distribution.manifest.v2+json";
pub const DOCKER_LIST: &str = "application/vnd.docker.distribution.manifest.list.v2+json";
pub const OCI_IMAGE: &str = "application/vnd.oci.image.manifest.v1+json";
pub const OCI_INDEX: &str = "application/vnd.oci.image.index.v1+json";

/// A password is valid for 12 hours, up to a whole second.
/// https://docs.aws.amazon.com/AmazonECR/latest/APIReference/API_GetAuthorizationToken.html
pub fn password_expires(now_ms: i64) -> i64 {
    now_ms.saturating_add(12 * 60 * 60 * 1000).div_euclid(1000) * 1000
}

/// The account and the Region in the host name of a registry.
pub fn registry(host: &str) -> Option<(String, String)> {
    let host = host.to_ascii_lowercase();
    let name = host.split(':').next()?;
    let (account, rest) = name.split_once(".dkr.ecr.")?;
    let region = rest.strip_suffix(".amazonaws.com")?;
    let known = account.len() == 12
        && account.bytes().all(|b| b.is_ascii_digit())
        && (1..=32).contains(&region.len())
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-');
    known.then(|| (account.into(), region.into()))
}

pub fn arn(region: &str, account: &str, name: &str) -> String {
    format!("arn:aws:ecr:{region}:{account}:repository/{name}")
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Place {
    Uploads,
    Blobs,
    Manifests,
}

/// What a path of the registry names: a repository, the kind of content and
/// what follows it.
pub fn place(path: &str) -> Option<(&str, Place, &str)> {
    let (front, reference) = path.strip_prefix("/v2/")?.rsplit_once('/')?;
    let (name, place) = [
        ("/blobs/uploads", Place::Uploads),
        ("/blobs", Place::Blobs),
        ("/manifests", Place::Manifests),
    ]
    .into_iter()
    .find_map(|(end, place)| Some((front.strip_suffix(end)?, place)))?;
    let plain = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    let bytes = name.as_bytes();
    let named = bytes.first().is_some_and(|b| plain(*b))
        && bytes.last().is_some_and(|b| plain(*b))
        && bytes.iter().all(|b| plain(*b) || b"._/-".contains(b));
    named.then_some((name, place, reference))
}

pub fn digest(text: &str) -> bool {
    text.strip_prefix("sha256:").is_some_and(|hex| {
        hex.len() == 64
            && hex
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
    })
}

pub fn tag(text: &str) -> bool {
    let word = |b: u8| b.is_ascii_alphanumeric() || b == b'_';
    (1..=128).contains(&text.len())
        && word(text.as_bytes()[0])
        && text.bytes().all(|b| word(b) || b == b'.' || b == b'-')
}

/// Whether `size` more bytes fit in the store, or the refusal.
pub fn room(stored: i64, size: i64, file: bool) -> Result<(), String> {
    let limit = if file { STORED_BYTES } else { MEMORY_BYTES };
    if stored.saturating_add(size) > limit {
        return Err(format!(
            "The simulator stores at most {} MiB of layers and manifests. Delete images that you no longer need.",
            limit >> 20
        ));
    }
    Ok(())
}

fn number(text: &str) -> Option<i64> {
    (!text.is_empty() && text.bytes().all(|b| b.is_ascii_digit()))
        .then(|| text.parse().ok())
        .flatten()
}

/// Whether the one Content-Range of a part continues an upload of this size
/// and fits the length of the body.
pub fn continues(ranges: &[&str], size: i64, length: Option<i64>) -> bool {
    let [range] = ranges else { return false };
    let (start, end) = range
        .strip_prefix("bytes ")
        .unwrap_or(range)
        .split_once('-')
        .unwrap_or((range, ""));
    let (Some(first), Some(last), Some(length)) = (number(start), number(end), length) else {
        return false;
    };
    first == size && last >= first && length > 0 && last - first == length - 1
}

/// The bytes that a client asks for when it resumes a download: where they
/// start and how many they are. None stands for the whole layer, and an error
/// says whether the range is well formed and only ends before the layer.
pub fn range(value: &str, size: i64) -> Result<Option<(i64, i64)>, bool> {
    if value.is_empty() {
        return Ok(None);
    }
    let value = value.strip_prefix("bytes=").ok_or(false)?;
    let mut found = Vec::new();
    let mut beyond = false;
    for item in value.split(',').map(str::trim).filter(|s| !s.is_empty()) {
        let (start, end) = item.split_once('-').ok_or(false)?;
        let (start, end) = (start.trim(), end.trim());
        if start.is_empty() {
            let count = number(end).ok_or(false)?.min(size);
            found.push((size - count, count));
            continue;
        }
        let first = number(start).ok_or(false)?;
        if first >= size {
            beyond = true;
            continue;
        }
        let last = if end.is_empty() {
            size - 1
        } else {
            number(end).filter(|n| *n >= first).ok_or(false)?
        };
        found.push((first, last.min(size - 1) - first + 1));
    }
    match found[..] {
        [] if beyond && size > 0 => Err(true),
        [one] => Ok(Some(one)),
        // A server may send the whole content for several ranges.
        _ => Ok(None),
    }
}

/// What the simulator reads of a manifest. `manifests` are those of an index.
#[derive(Clone, Debug, Default, Deserialize, PartialEq)]
#[serde(default, rename_all = "camelCase")]
pub struct Manifest {
    pub schema_version: Option<i64>,
    pub media_type: Option<String>,
    pub config: Option<Descriptor>,
    pub layers: Option<Vec<Descriptor>>,
    pub manifests: Option<Vec<Descriptor>>,
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq)]
#[serde(default, rename_all = "camelCase")]
pub struct Descriptor {
    pub media_type: Option<String>,
    pub digest: Option<String>,
    pub size: Option<i64>,
}
impl Descriptor {
    pub fn digest(&self) -> &str {
        self.digest.as_deref().unwrap_or_default()
    }
    pub fn size(&self) -> i64 {
        self.size.unwrap_or_default()
    }
}

impl Manifest {
    /// The layers and the configuration of an image. An index has none.
    pub fn blobs(&self) -> Vec<&Descriptor> {
        let Some(config) = &self.config else {
            return Vec::new();
        };
        let layers = self.layers.iter().flatten();
        layers.chain(core::iter::once(config)).collect()
    }
    pub fn children(&self) -> &[Descriptor] {
        self.manifests.as_deref().unwrap_or_default()
    }
    /// Whether this is an image or an index of that media type.
    pub fn is(&self, media: &str) -> bool {
        let named = self.media_type.as_deref().unwrap_or_default();
        let shaped = match media {
            DOCKER_IMAGE | OCI_IMAGE => self.config.is_some() && self.children().is_empty(),
            DOCKER_LIST | OCI_INDEX => {
                self.config.is_none() && self.layers.as_ref().is_none_or(Vec::is_empty)
            }
            _ => false,
        };
        self.schema_version == Some(2)
            && (named.is_empty() || named == media)
            && shaped
            && self.blobs().iter().all(|blob| digest(blob.digest()))
    }
}

/// The blobs that an image needs, each once. An error names the digest that
/// the manifest gives two sizes.
pub fn needed<'a>(blobs: &[&'a Descriptor]) -> Result<Vec<(&'a str, i64)>, &'a str> {
    let mut found: Vec<(&str, i64)> = Vec::new();
    for blob in blobs {
        match found.iter().find(|(digest, _)| *digest == blob.digest()) {
            Some((digest, size)) if *size != blob.size() => return Err(digest),
            Some(_) => {}
            None => found.push((blob.digest(), blob.size())),
        }
    }
    Ok(found)
}

/// Why an entry of a batch names no image, before the repository is read.
pub fn unnamed(digest_text: &str, tag: &str) -> Option<(&'static str, &'static str)> {
    if digest_text.is_empty() && tag.is_empty() {
        return Some((
            "MissingDigestAndTag",
            "Invalid request parameters: both tag and digest cannot be null",
        ));
    }
    (!digest_text.is_empty() && !digest(digest_text)).then_some((
        "InvalidImageDigest",
        "Invalid request parameters: image digest should satisfy the regex '[a-zA-Z0-9-_+.]+:[a-fA-F0-9]+'",
    ))
}

/// Whether the filter of a request takes an image. Images are never archived.
pub fn wanted(image_status: &str, tag_status: &str, tagged: bool) -> bool {
    matches!(image_status, "" | "ACTIVE" | "ANY")
        && match tag_status {
            "TAGGED" => tagged,
            "UNTAGGED" => !tagged,
            _ => true,
        }
}

/// Whether the settings of a repository forbid that a tag moves to another image.
pub fn fixed(mode: &str, exclusions: &[&str], tag: &str) -> bool {
    let excluded = mode.ends_with("_WITH_EXCLUSION") && exclusions.iter().any(|f| fits(f, tag));
    mode.starts_with("IMMUTABLE") != excluded
}

/// A filter has letters, digits, `.`, `_`, `-` and `*` for any text.
fn fits(filter: &str, tag: &str) -> bool {
    let Some((first, rest)) = filter.split_once('*') else {
        return filter == tag;
    };
    let Some(mut tail) = tag.strip_prefix(first) else {
        return false;
    };
    let (middle, last) = rest.rsplit_once('*').unwrap_or(("", rest));
    for part in middle.split('*') {
        let Some(at) = tail.find(part) else {
            return false;
        };
        tail = &tail[at + part.len()..];
    }
    tail.ends_with(last)
}

pub fn unknown_repository(name: &str, account: &str) -> String {
    format!("The repository with name '{name}' does not exist in the registry with id '{account}'")
}

pub fn not_empty(name: &str, account: &str) -> String {
    format!(
        "The repository with name '{name}' in registry with id '{account}' cannot be deleted because it still contains images"
    )
}

/// How a refusal names a member that the request left out.
pub fn or_null(text: &str) -> String {
    if text.is_empty() { "null" } else { text }.to_string()
}

/// The official form of a repository name.
pub fn repository_name(name: &str) -> bool {
    let word = |word: &str| {
        let plain = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
        !word.is_empty() && word.bytes().all(plain)
    };
    (2..=256).contains(&name.len())
        && name
            .split('/')
            .all(|part| part.split(['.', '_', '-']).all(word))
}

/// Why the console form for the tag mutability of a repository was refused.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SettingRefusal {
    Denied,
    Invalid,
    TooLarge,
    MediaType,
    Missing,
    ReadOnly,
    RevisionRequired,
    Stale,
    Unavailable,
}
impl SettingRefusal {
    /// The HTTP status, the code and the message.
    pub fn answer(self) -> (u16, &'static str, &'static str) {
        match self {
            Self::Denied => (
                403,
                "AccessDenied",
                "An authenticated local operator acting as self is required.",
            ),
            Self::Invalid => (
                400,
                "InvalidSelection",
                "Supply one exact repository, one plain tag mode and a single selected revision when saving.",
            ),
            Self::TooLarge => (
                413,
                "RequestTooLarge",
                "The local ECR settings body exceeds 128 bytes.",
            ),
            Self::MediaType => (
                415,
                "UnsupportedMediaType",
                "Use an uncompressed application/json body.",
            ),
            Self::Missing => (
                404,
                "RepositoryNotFound",
                "That ECR repository does not exist.",
            ),
            Self::ReadOnly => (
                409,
                "ReadOnlySetting",
                "Only plain tag mutability without exclusion filters is editable.",
            ),
            Self::RevisionRequired => (
                428,
                "RevisionRequired",
                "Select the current ECR setting before saving.",
            ),
            Self::Stale => (
                412,
                "StaleRevision",
                "ECR repository settings changed. Reopen the editor before saving.",
            ),
            Self::Unavailable => (
                500,
                "StorageUnavailable",
                "Local ECR settings storage is unavailable.",
            ),
        }
    }
}

/// A tag mode without exclusion filters, which the form can show and change.
pub fn plain_mode(mode: &str) -> bool {
    matches!(mode, "MUTABLE" | "IMMUTABLE")
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec;

    #[test]
    fn names_of_the_registry() {
        let host = "000000000000.DKR.ecr.us-east-1.amazonaws.com:443";
        assert_eq!(
            registry(host),
            Some(("000000000000".into(), "us-east-1".into()))
        );
        for other in [
            "127.0.0.1:4566",
            "00000000000.dkr.ecr.us-east-1.amazonaws.com",
            "000000000000.dkr.ecr..amazonaws.com",
            "000000000000.dkr.ecr.us-east-1.amazonaws.com.example",
        ] {
            assert_eq!(registry(other), None, "{other}");
        }
        assert_eq!(
            place("/v2/team/app/blobs/uploads/"),
            Some(("team/app", Place::Uploads, ""))
        );
        assert_eq!(
            place("/v2/app/blobs/sha256:0"),
            Some(("app", Place::Blobs, "sha256:0"))
        );
        assert_eq!(
            place("/v2/a--b/manifests/v1"),
            Some(("a--b", Place::Manifests, "v1"))
        );
        for other in [
            "/v2/",
            "/v2/app/tags/list",
            "/v2/-app/blobs/x",
            "/v2/App/blobs/x",
        ] {
            assert_eq!(place(other), None, "{other}");
        }
        for name in ["app", "team/web-app_1.x", "a1"] {
            assert!(repository_name(name), "{name}");
        }
        for name in ["a", "App", "a--b", "/app", "app/", "team//app", "a.-b"] {
            assert!(!repository_name(name), "{name}");
        }
        assert!(tag("_v1.0-x") && !tag("-v1") && !tag("") && !tag(&"a".repeat(129)));
        assert!(digest(&format!("sha256:{}", "a".repeat(64))));
        assert!(!digest(&format!("sha256:{}", "A".repeat(64))));
        assert_eq!(password_expires(1_999), 43_201_000);
    }

    #[test]
    fn ranges_of_an_upload_and_a_download() {
        assert!(continues(&["0-9"], 0, Some(10)) && continues(&["bytes 5-5"], 5, Some(1)));
        for (ranges, size, length) in [
            (vec!["0-9"], 1, Some(10)),
            (vec!["0-9"], 0, Some(9)),
            (vec!["0-9"], 0, None),
            (vec!["+0-9"], 0, Some(10)),
            (vec!["9-0"], 9, Some(1)),
            (vec!["0-9", "0-9"], 0, Some(10)),
            (vec!["0"], 0, Some(1)),
        ] {
            assert!(!continues(&ranges, size, length), "{ranges:?}");
        }
        assert_eq!(range("", 10), Ok(None));
        assert_eq!(range("bytes=2-", 10), Ok(Some((2, 8))));
        assert_eq!(range("bytes=-3", 10), Ok(Some((7, 3))));
        assert_eq!(range("bytes=2-99", 10), Ok(Some((2, 8))));
        assert_eq!(range("bytes=0-1,4-5", 10), Ok(None));
        assert_eq!(range("bytes=10-", 10), Err(true));
        assert_eq!(range("bytes=5-4", 10), Err(false));
        assert_eq!(range("items=0-1", 10), Err(false));
    }

    #[test]
    fn tags_limits_and_manifests() {
        assert!(room(STORED_BYTES - 1, 1, true).is_ok());
        assert!(room(STORED_BYTES, 1, true).is_err_and(|m| m.contains("4096 MiB")));
        assert!(room(MEMORY_BYTES, 1, false).is_err_and(|m| m.contains("512 MiB")));
        assert!(fixed("IMMUTABLE", &[], "v1") && !fixed("MUTABLE", &[], "v1"));
        assert!(!fixed("IMMUTABLE_WITH_EXCLUSION", &["dev*"], "dev-1"));
        assert!(fixed("IMMUTABLE_WITH_EXCLUSION", &["dev*"], "v1"));
        assert!(fixed("MUTABLE_WITH_EXCLUSION", &["v*"], "v1"));
        assert!(fits("a*b*c", "a-b-b-c") && !fits("a*b*c", "a-c") && !fits("ab*ba", "aba"));
        let blob = |size| Descriptor {
            digest: Some(format!("sha256:{}", "0".repeat(64))),
            size: Some(size),
            ..Default::default()
        };
        let image = Manifest {
            schema_version: Some(2),
            config: Some(blob(3)),
            layers: Some(vec![blob(3)]),
            ..Default::default()
        };
        assert!(image.is(OCI_IMAGE) && !image.is(OCI_INDEX) && !image.is("text/plain"));
        assert_eq!(needed(&image.blobs()).map(|b| b.len()), Ok(1));
        assert!(needed(&[&blob(3), &blob(4)]).is_err());
    }
}
