//! Which requests are those of a client of a container registry. The main endpoint
//! of the emulator serves the AWS APIs too, which know a request by its host, its
//! path or its signature. The names follow the OCI Distribution Specification.
use crate::form::Form;
use regex::Regex;
use std::sync::LazyLock;

macro_rules! part {
    () => {
        "[a-z0-9]+(?:(?:\\.|__?|-+)[a-z0-9]+)*"
    };
}
macro_rules! name {
    () => {
        concat!(part!(), "(?:/", part!(), ")*")
    };
}
macro_rules! pattern {
    ($name:ident, $($text:expr),+) => {
        static $name: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(concat!($($text),+)).expect("the pattern is valid"));
    };
}
pattern!(
    PATH,
    "^/v2/(?:",
    name!(),
    "/(?:manifests/[A-Za-z0-9_][A-Za-z0-9_.:-]*|blobs/sha256:[0-9a-f]{64}|blobs/uploads/[A-Za-z0-9_-]*|referrers/sha256:[0-9a-f]{64}|tags/list))?$"
);
// The account and the Region of a registry.
pattern!(PREFIX, r"^[0-9]{12}\.dkr\.ecr\.[a-z0-9-]{1,32}\.");
pattern!(
    HOST,
    r"^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$"
);
pattern!(
    IMAGE,
    r"^([0-9]{12})\.dkr\.ecr\.([a-z0-9-]{1,32})\.(?:amazonaws\.com|localhost(?::[0-9]{1,5})?)/(",
    name!(),
    r")(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})|@(sha256:[0-9a-f]{64}))?$"
);

pub fn is_registry_path(path: &str) -> bool {
    PATH.is_match(path)
}

/// Where the registry of a Region is.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Place {
    /// The host in the URI of a repository, and its port.
    pub name: String,
    pub port: u16,
    /// The registry's name in AWS, on the port of HTTPS, or empty.
    pub official: String,
    /// For a client on this machine that cannot resolve the name, or empty.
    pub local: String,
}

/// What to do with a request.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Admission {
    /// A client can wait for this answer before it sends its token. Docker does since
    /// its images are in containerd. ECR has no public repository.
    Challenge,
    Foreign,
    Upload,
    Other,
}

impl Place {
    /// Reads the URI of a repository.
    pub fn of(uri: &str) -> Result<Self, &'static str> {
        let authority = uri
            .split_once(['/', '?', '#'])
            .map_or(uri, |(host, _)| host);
        let (name, port) = match authority.split_once(':') {
            Some((name, port)) => (name, Some(port)),
            None => (authority, None),
        };
        if !HOST.is_match(name) {
            return Err("the AWS Emulator does not name its container registry");
        }
        let port = match port.filter(|port| !port.is_empty()) {
            Some(port) => port.parse().ok().filter(|port| *port != 0),
            None => Some(443),
        };
        let port = port.ok_or("the container registry of the AWS Emulator has no valid port")?;
        let prefix = PREFIX.find(name);
        Ok(Self {
            name: name.into(),
            port,
            official: prefix.map_or_else(String::new, |found| {
                format!("{}amazonaws.com", found.as_str())
            }),
            local: String::new(),
        })
    }

    /// The host as clients write it, without the port of HTTPS.
    pub fn authority(&self) -> String {
        match self.port {
            443 => self.name.clone(),
            port => format!("{}:{port}", self.name),
        }
    }

    /// The host of a request as the emulator knows it.
    pub fn known(&self, host: &str) -> String {
        if host.eq_ignore_ascii_case(&self.local) {
            return self.authority();
        }
        host.to_lowercase()
    }

    /// Whether a client means this registry by the host.
    pub fn serves(&self, host: &str) -> bool {
        [&self.authority(), &self.official, &self.local]
            .iter()
            .any(|name| !name.is_empty() && host.eq_ignore_ascii_case(name))
    }

    /// Tells the requests of a registry client from others. `path` is the one that the
    /// client wrote.
    pub fn admit(
        &self,
        method: &str,
        host: &str,
        path: &str,
        query: &str,
        tokens: &[&[u8]],
    ) -> Admission {
        if !self.serves(host) || !is_registry_path(path) {
            return Admission::Foreign;
        }
        let basic = match tokens {
            [] if path != "/v2/" => return Admission::Challenge,
            [] => true,
            [token] => token.starts_with(b"Basic "),
            _ => false,
        };
        // The emulator could read a query in another way that this cannot read.
        let plain = Form::parse(query).is_some_and(|query| {
            query
                .iter()
                .all(|(name, _)| !name.to_lowercase().starts_with("x-amz-"))
        });
        if !basic || !plain {
            return Admission::Foreign;
        }
        if path.contains("/blobs/uploads/") && matches!(method, "PATCH" | "PUT") {
            return Admission::Upload;
        }
        Admission::Other
    }
}

/// The parts of an image URI in Amazon ECR.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ImageName {
    pub account: String,
    pub region: String,
    pub repository: String,
    /// A tag or a digest.
    pub reference: String,
    /// The URI without them.
    pub untagged: String,
}

impl ImageName {
    pub fn parse(uri: &str) -> Option<Self> {
        let parts = IMAGE.captures(uri)?;
        let found = parts.get(4).or(parts.get(5));
        Some(Self {
            account: parts[1].into(),
            region: parts[2].into(),
            repository: parts[3].into(),
            reference: found.map_or("latest", |found| found.as_str()).into(),
            untagged: uri[..found.map_or(uri.len(), |found| found.start() - 1)].into(),
        })
    }
}

#[test]
fn only_the_requests_of_a_registry_client_are_admitted() {
    const NAME: &str = "000000000000.dkr.ecr.us-east-1.localhost";
    const OFFICIAL: &str = "000000000000.dkr.ecr.us-east-1.amazonaws.com";
    const MANIFEST: &str = "/v2/tides/high/manifests/low";
    let host = format!("{NAME}:45489");
    let place = Place::of(&format!("{host}/tides")).unwrap();
    assert_eq!((place.port, place.official.as_str()), (45489, OFFICIAL));
    assert_eq!(Place::of(&format!("{NAME}/tides")).unwrap().port, 443);
    let plain = Place::of("registry.localhost:5000/tides").unwrap();
    assert!(plain.official.is_empty() && !plain.serves(""));
    for uri in [
        "tides",
        "a b/tides",
        &format!("{NAME}:0/a"),
        &format!("{NAME}:70000/a"),
    ] {
        assert!(Place::of(uri).is_err(), "{uri}");
    }
    let token: &[u8] = b"Basic dGlkZQ==";
    let ask = |host: &str, target: &str, tokens: &[&[u8]]| {
        let (path, query) = target.split_once('?').unwrap_or((target, ""));
        place.admit("PUT", host, path, query, tokens)
    };
    for (host, target) in [
        (host.as_str(), "/"),
        (&host, "/v2/apis"),
        (&host, "/v2"),
        (
            &host,
            &format!("{MANIFEST}?X-Amz-Algorithm=AWS4-HMAC-SHA256"),
        ),
        (
            &host,
            &format!("{MANIFEST}?a;x-amz-algorithm=AWS4-HMAC-SHA256"),
        ),
        ("forecasts.s3.amazonaws.com", MANIFEST),
        (&format!("{NAME}:1"), MANIFEST),
        (NAME, MANIFEST),
        ("000000000000.dkr.ecr.eu-west-1.amazonaws.com", MANIFEST),
        (&format!("{OFFICIAL}:45489"), MANIFEST),
        (&host, "/v2/tides/../../restapis/manifests/low"),
        (&host, "/v2/tides%2f..%2f..%2frestapis/manifests/low"),
    ] {
        assert_eq!(
            ask(host, target, &[token]),
            Admission::Foreign,
            "{host}{target}"
        );
    }
    let signed: &[u8] = b"AWS4-HMAC-SHA256 Credential=a";
    assert_eq!(ask(&host, MANIFEST, &[signed]), Admission::Foreign);
    assert_eq!(ask(&host, MANIFEST, &[token, signed]), Admission::Foreign);
    assert_eq!(ask(&host, MANIFEST, &[]), Admission::Challenge);
    assert_eq!(ask(&host, "/v2/", &[]), Admission::Other);
    assert_eq!(
        ask(&host.to_uppercase(), MANIFEST, &[token]),
        Admission::Other
    );
    assert_eq!(ask(OFFICIAL, MANIFEST, &[token]), Admission::Other);
    assert_eq!(
        ask(&host, "/v2/tides/blobs/uploads/a", &[token]),
        Admission::Upload
    );
    let image = ImageName::parse(&format!("{host}/tides/high:low")).unwrap();
    assert_eq!(
        (image.repository.as_str(), image.reference.as_str()),
        ("tides/high", "low")
    );
    assert_eq!(image.untagged, format!("{host}/tides/high"));
}
