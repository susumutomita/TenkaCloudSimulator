//! Package URLs, package identities and the order of their versions. A name or
//! a version in another form than that of its ecosystem names no package, so no
//! rule could ever match it.
use super::invalid;
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    python_package::{self, number},
    value::Failure,
};

/// A version as a key that compares in the order of its ecosystem.
type Order = Vec<String>;

struct Ecosystem {
    id: &'static str,
    name: Regex,
    version: Regex,
    /// Nothing for an ecosystem whose order of versions the simulator does not know.
    order: Option<fn(&str) -> Option<Order>>,
}

/// <https://semver.org/#is-there-a-suggested-regular-expression-regex-to-check-a-semver-string>
const WHOLE_SEMVER: &str = concat!(
    r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)",
    r"(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?",
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
);
const PLAIN: &str = r"^[0-9A-Za-z._+-]+$";
const DOTTED: &str = r"^[A-Za-z0-9._-]+$";

fn compiled(pattern: &str) -> Regex {
    Regex::new(pattern).expect("package pattern")
}

static ECOSYSTEMS: LazyLock<[Ecosystem; 7]> = LazyLock::new(|| {
    let semver = format!("^{WHOLE_SEMVER}");
    let of = |id, name, version: &str, order| Ecosystem {
        id,
        name: compiled(name),
        version: compiled(version),
        order,
    };
    [
        of(
            "cargo",
            r"^[A-Za-z][A-Za-z0-9_-]*$",
            &semver,
            Some(three as fn(&str) -> _),
        ),
        of(
            "npm",
            r"^(?:@[A-Za-z0-9._~!*'()-]+/)?[A-Za-z0-9._~!*'()-]+$",
            &semver,
            Some(three),
        ),
        of(
            "golang",
            r"^[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*$",
            &format!("^v?{WHOLE_SEMVER}"),
            Some(|text| three(text.strip_prefix('v').unwrap_or(text))),
        ),
        // NuGet compares pre-release labels without case.
        of(
            "nuget",
            DOTTED,
            PLAIN,
            Some(|text| release(&text.to_lowercase())),
        ),
        of(
            "pypi",
            r"^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$",
            r"^[^\t\n\x0C\r ]+$",
            Some(python_package::version),
        ),
        of("gem", DOTTED, PLAIN, None),
        of("maven", r"^[A-Za-z0-9._-]+:[A-Za-z0-9._-]+$", PLAIN, None),
    ]
});

impl Ecosystem {
    fn of(id: &str) -> Option<&'static Self> {
        ECOSYSTEMS.iter().find(|one| one.id == id)
    }
    /// One whole version and its order, where that is known. A bound of a range
    /// may lack numbers; this may not.
    fn exact(&self, version: &str) -> Option<Option<Order>> {
        if !self.version.is_match(version) {
            return None;
        }
        match self.order {
            None => Some(None),
            Some(order) => order(version).map(Some),
        }
    }
    /// A package name in the form that is compared. NuGet IDs have no case, and
    /// a package URL holds a Go module in lower case.
    fn compared(&self, name: &str) -> String {
        match self.id {
            "pypi" => python_package::normalized(name),
            "nuget" | "golang" => name.to_lowercase(),
            _ => name.into(),
        }
    }
}

/// <https://semver.org/#backusnaur-form-grammar-for-valid-semver-versions>, with
/// the missing and the fourth number that version ranges and NuGet have.
static RELEASE: LazyLock<Regex> = LazyLock::new(|| {
    compiled(concat!(
        r"^([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?(?:\.([0-9]+))?",
        r"(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$"
    ))
});

/// A version of three numbers, as npm and Cargo have them.
fn three(text: &str) -> Option<Order> {
    match RELEASE.captures(text)?.get(4) {
        None => release(text),
        Some(_) => None,
    }
}

/// The order of <https://semver.org/#spec-item-11>. A missing number is 0, so
/// that a range can say >=1.0. Build metadata does not take part.
fn release(text: &str) -> Option<Order> {
    let found = RELEASE.captures(text)?;
    let part = |at: usize| found.get(at).map_or("", |part| part.as_str());
    let mut key = (1..5).map(|at| number(part(at))).collect::<Vec<_>>();
    if part(5).is_empty() {
        // A release follows all of its pre-releases.
        key.push("~".into());
        return Some(key);
    }
    key.extend(part(5).split('.').map(|label| {
        if label.bytes().all(|b| b.is_ascii_digit()) {
            format!("0{}", number(label))
        } else {
            format!("1{label}")
        }
    }));
    Some(key)
}

/// The one package version under evaluation.
#[derive(Debug)]
pub(super) struct Package {
    ecosystem: &'static str,
    name: String,
    version: String,
    order: Option<Order>,
    /// The order without the local version (2.0.0 of 2.0.0+cpu), which PEP 440
    /// compares with a version that has none.
    public: Option<Order>,
}

impl Package {
    fn against(&self, version: &str) -> Option<&Order> {
        self.public
            .as_ref()
            .filter(|_| !version.contains('+'))
            .or(self.order.as_ref())
    }

    /// The package version that a package URL names. What cannot be read is
    /// refused: an answer about another package would be wrong.
    pub(super) fn read(purl: &str) -> Result<Self, Failure> {
        let refuse = |why: &str| {
            invalid(
                "purl",
                format!("'{purl}' is not a package URL that the simulator can evaluate: {why}."),
            )
        };
        let bare = purl.split('#').next().unwrap_or_default();
        let bare = bare.split('?').next().unwrap_or_default();
        let bare = bare.strip_prefix("pkg:").unwrap_or(bare);
        let (id, path) = bare.split_once('/').unwrap_or((bare, ""));
        let forms = Ecosystem::of(id).ok_or_else(|| {
            refuse("the supported types are cargo, gem, golang, maven, npm, nuget and pypi")
        })?;
        let path = path.trim_matches('/');
        let (path, version) = path
            .rfind('@')
            .filter(|&at| !path[at..].contains('/'))
            .map(|at| (&path[..at], &path[at + 1..]))
            .ok_or_else(|| refuse("it has no version"))?;
        let decoded = |part| {
            unescaped(part)
                .filter(|part| !part.is_empty())
                .ok_or_else(|| refuse("its name or version is empty or badly encoded"))
        };
        let parts = path
            .split('/')
            .map(decoded)
            .collect::<Result<Vec<_>, _>>()?;
        let version = decoded(version)?;
        let name = parts.join(if id == "maven" { ":" } else { "/" });
        if !forms.name.is_match(&name) {
            return Err(refuse(&format!("its name is not a {id} package name")));
        }
        let order = forms
            .exact(&version)
            .ok_or_else(|| refuse(&format!("its version is not a {id} version")))?;
        let public = version
            .split_once('+')
            .filter(|_| id == "pypi")
            .and_then(|(public, _)| forms.order?(public));
        Ok(Self {
            ecosystem: forms.id,
            name: forms.compared(&name),
            version,
            order,
            public,
        })
    }
}

/// The text of a path segment, or nothing for an escape that is none.
fn unescaped(part: &str) -> Option<String> {
    let bad = part.split('%').skip(1).any(|escape| {
        !escape
            .as_bytes()
            .get(..2)
            .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit))
    });
    let text = percent_encoding::percent_decode_str(part).decode_utf8();
    text.ok().filter(|_| !bad).map(Into::into)
}

/// A `PackageIdentity`: a package, or some of its versions.
#[derive(Debug)]
pub(super) struct Identity {
    ecosystem: &'static str,
    name: String,
    version: String,
    order: Option<Order>,
    bounds: Vec<Bound>,
}

#[derive(Debug)]
struct Bound {
    operator: String,
    version: String,
    order: Order,
}

static COMPARISON: LazyLock<Regex> =
    LazyLock::new(|| compiled(r"^(>=|<=|=|>|<)[\t\n\x0C\r ]*([^\t\n\x0C\r <>=]+)$"));

impl Identity {
    /// `path` names the identity in a refusal.
    pub(super) fn read(path: &str, value: &Fields) -> Result<Self, Failure> {
        let id = text(value, "ecosystem");
        let wrong = |member: &str, message| Err(invalid(&format!("{path}{member}"), message));
        let Some(forms) = Ecosystem::of(id) else {
            return wrong(
                "/ecosystem",
                format!("'{id}' is not a supported package ecosystem."),
            );
        };
        let name = text(value, "name");
        if !forms.name.is_match(name) {
            return wrong("/name", format!("'{name}' is not a {id} package name."));
        }
        let version = text(value, "version");
        let mut order = None;
        if !version.is_empty() {
            let Some(exact) = forms.exact(version) else {
                return wrong(
                    "/version",
                    format!("'{version}' is not a {id} package version."),
                );
            };
            order = exact;
        }
        let range = text(value, "versionRange");
        let mut bounds = Vec::new();
        if !range.is_empty() {
            if !version.is_empty() {
                return wrong(
                    "",
                    "version and versionRange are mutually exclusive.".into(),
                );
            }
            let Some(order) = forms.order else {
                return wrong(
                    "/versionRange",
                    format!(
                        "The simulator does not order {id} versions. Use version, or omit both to match every version."
                    ),
                );
            };
            for part in range.split(',') {
                let Some(bound) = Bound::read(part.trim(), order) else {
                    return wrong(
                        "/versionRange",
                        format!("'{range}' is not a valid {id} package version range."),
                    );
                };
                bounds.push(bound);
            }
        }
        Ok(Self {
            ecosystem: forms.id,
            name: forms.compared(name),
            version: version.into(),
            order,
            bounds,
        })
    }

    pub(super) fn covers(&self, package: &Package) -> bool {
        // Two spellings of one version are the same version where the order is known.
        let same = self.version.is_empty()
            || self.version == package.version
            || (self.order.is_some() && self.order.as_ref() == package.against(&self.version));
        self.ecosystem == package.ecosystem
            && self.name == package.name
            && same
            && self.bounds.iter().all(|bound| bound.holds(package))
    }
}

impl Bound {
    fn read(text: &str, order: fn(&str) -> Option<Order>) -> Option<Self> {
        let found = COMPARISON.captures(text)?;
        Some(Self {
            operator: found[1].into(),
            version: found[2].into(),
            order: order(&found[2])?,
        })
    }
    fn holds(&self, package: &Package) -> bool {
        let compared = package
            .against(&self.version)
            .map(|own| own.cmp(&self.order));
        compared.is_some_and(|compared| match self.operator.as_str() {
            "=" => compared.is_eq(),
            ">" => compared.is_gt(),
            ">=" => compared.is_ge(),
            "<" => compared.is_lt(),
            _ => compared.is_le(),
        })
    }
}
