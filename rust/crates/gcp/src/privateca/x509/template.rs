//! Certificates, signing requests and revocation lists as they are written. The
//! extensions have the order in which Go writes them.
use super::certificate::*;
use super::der::{self, Oid, Reader};
use super::key::{IssuerKey, Public, identifier};
use super::text::{self, Range, Uri, is_host, is_mail, is_mapped, quote};
use super::{Text, pem};
use crate::front::{Fault, Result, wrong};
use crate::message::{self, quoted};
use crate::privateca::SECOND;
use crate::privateca::messages::*;
use tenka_sim_core::Host;

const MOST_URLS: usize = 10;
/// Of a text that a refusal repeats.
const SHOWN: usize = 80;

impl ObjectId {
    fn numbers(&self) -> Result<Oid> {
        let p = &self.path;
        let is_right = (2..=32).contains(&p.len())
            && p.iter().all(|n| *n >= 0)
            && p[0] <= 2
            && (p[0] == 2 || p[1] <= 39);
        if !is_right {
            return Err(wrong(
                "objectIdPath must have the 2 to 32 numbers of an object identifier.",
            ));
        }
        Ok(p.clone())
    }
    /// With dots, as others write it.
    pub fn text(&self) -> Result<String> {
        Ok(dotted(&self.numbers()?))
    }
}

pub fn check_urls(given: &[String]) -> Result<()> {
    if given.len() > MOST_URLS {
        return Err(wrong(format!(
            "The simulator takes at most {MOST_URLS} URLs for one member."
        )));
    }
    for text in given {
        let is_hosted = Uri::parse(text).is_ok_and(|uri| !uri.host.is_empty());
        if !is_hosted || text.len() > 2048 {
            return Err(wrong(format!(
                "{} is not a URL with a host.",
                quoted(text, SHOWN)
            )));
        }
    }
    Ok(())
}

/// True for a name without parts.
pub fn is_empty_name(name: &[u8]) -> bool {
    name.len() <= 2
}

fn encode_subject(subject: Option<&Subject>) -> Result<Vec<u8>> {
    let Some(subject) = subject else {
        return Ok(der::sequence(&[]));
    };
    let attribute = |id: &[i64], value: &str| der::sequence(&[der::oid(id), der::text(value)]);
    let mut plain = subject.clone();
    let mut parts = Vec::new();
    for (_, number, member) in ATTRIBUTES {
        let value = member(&mut plain);
        if !value.is_empty() {
            parts.push(der::set(vec![attribute(&[2, 5, 4, number], value)]));
        }
    }
    if !parts.is_empty() && !subject.sequence.is_empty() {
        return Err(wrong("A subject has rdnSequence or the other members."));
    }
    for names in &subject.sequence {
        let mut set = Vec::new();
        for a in &names.attributes {
            let known = ATTRIBUTES.iter().find(|(kind, ..)| a.kind == *kind);
            if known.is_none() == a.id.is_none() || a.value.is_empty() {
                return Err(wrong(
                    "An attribute of a subject has a value and either a type or an objectId.",
                ));
            }
            let id = match (&a.id, known) {
                (Some(id), _) => id.numbers()?,
                (None, known) => vec![2, 5, 4, known.map_or(0, |(_, number, _)| *number)],
            };
            set.push(attribute(&id, &a.value));
        }
        if set.is_empty() {
            return Err(wrong("Each part of rdnSequence has attributes."));
        }
        parts.push(der::set(set));
    }
    Ok(der::sequence(&parts))
}

/// What a certificate will have. new sets what the config says, and the others
/// set the rest.
#[derive(Clone, Default)]
pub struct Template {
    pub subject: Vec<u8>,
    others: Others,
    usage: u16,
    purposes: Vec<Oid>,
    has_basic: bool,
    pub is_ca: bool,
    length: Option<i64>,
    policies: Vec<Oid>,
    ocsp: Vec<String>,
    constraints: Constraints,
    additional: Vec<Extended>,
    pub serial: Vec<u8>,
    not_before: i64,
    pub not_after: i64,
    pub subject_key: Vec<u8>,
    pub issuer_urls: Vec<String>,
    pub list_urls: Vec<String>,
}

fn others(given: &SubjectAltNames) -> Result<Others> {
    let refused = |rule: &str, text: &str| wrong(format!("{rule}, not {}.", quoted(text, SHOWN)));
    if let Some(name) = given.dns.iter().find(|name| !is_host(name)) {
        return Err(refused("dnsNames must hold host names", name));
    }
    if let Some(mail) = given.emails.iter().find(|mail| !is_mail(mail)) {
        return Err(refused("emailAddresses must hold e-mail addresses", mail));
    }
    let address = |text: &String| {
        let rule = "ipAddresses must hold IPv4 and IPv6 addresses";
        text::address(text).ok_or_else(|| refused(rule, text))
    };
    let addresses = given.addresses.iter().map(address).collect::<Result<_>>()?;
    let uri = |text: &String| {
        let uri = Uri::parse(text).ok().filter(|uri| !uri.scheme.is_empty());
        uri.ok_or_else(|| refused("uris must hold absolute URIs", text))
    };
    Ok(Others {
        dns: given.dns.clone(),
        emails: given.emails.clone(),
        addresses,
        uris: given.uris.iter().map(uri).collect::<Result<_>>()?,
    })
}

fn ranges(given: &[String]) -> Result<Vec<Range>> {
    let read = |text: &String| {
        Range::parse(text).ok_or_else(|| {
            let shown = quoted(text, SHOWN);
            wrong(format!(
                "An IP range must be in CIDR notation, not {shown}."
            ))
        })
    };
    given.iter().map(read).collect()
}

impl Template {
    pub fn new(config: &CertificateConfig) -> Result<Self> {
        let mut made = Self {
            subject: encode_subject(config.subject.subject.as_ref())?,
            ..Self::default()
        };
        if let Some(names) = &config.subject.other_names {
            made.others = others(names)?;
        }
        made.apply(config.x509.as_ref().unwrap_or(&X509Parameters::default()))?;
        Ok(made)
    }

    /// Sets the extensions that the parameters describe.
    fn apply(&mut self, p: &X509Parameters) -> Result<()> {
        if let Some(usage) = &p.usage {
            if let Some(mut base) = usage.base.clone() {
                let bits = USAGES.iter().enumerate();
                let bits = bits.filter_map(|(i, member)| member(&mut base).then_some(1 << i));
                self.usage = bits.sum();
            }
            if let Some(mut extended) = usage.extended.clone() {
                for (number, member) in PURPOSES {
                    if *member(&mut extended) {
                        self.purposes.push(purpose(number).into());
                    }
                }
            }
            for id in &usage.unknown {
                self.purposes.push(id.numbers()?);
            }
        }
        let default = CaOptions {
            is_ca: Some(false),
            length: None,
        };
        let options = p.authority.as_ref().unwrap_or(&default);
        self.has_basic = options.is_ca.is_some();
        self.is_ca = options.is_ca == Some(true);
        self.length = options.length;
        if self.length.is_some_and(|length| length < 0 || !self.is_ca) {
            return Err(wrong(
                "maxIssuerPathLength must be at least 0 and needs isCa.",
            ));
        }
        let policies = p.policies.iter().map(ObjectId::numbers);
        self.policies = policies.collect::<Result<_>>()?;
        check_urls(&p.ocsp)?;
        self.ocsp.clone_from(&p.ocsp);
        if let Some(n) = &p.constraints {
            let trees = |dns: &[String], ips, emails: &[String], uris: &[String]| {
                Ok::<_, Fault>(Subtrees {
                    dns: dns.into(),
                    ranges: ranges(ips)?,
                    emails: emails.into(),
                    uris: uris.into(),
                })
            };
            let permitted = &n.permitted_ips;
            self.constraints = Constraints {
                critical: n.critical,
                permitted: trees(
                    &n.permitted_dns,
                    permitted,
                    &n.permitted_emails,
                    &n.permitted_uris,
                )?,
                excluded: trees(
                    &n.excluded_dns,
                    &n.excluded_ips,
                    &n.excluded_emails,
                    &n.excluded_uris,
                )?,
            };
        }
        for x in &p.additional {
            let id = x.id.numbers()?;
            if is_own(&id) || self.additional.iter().any(|before| before.id == id) {
                let id = dotted(&id);
                return Err(wrong(format!(
                    "additionalExtensions holds the extension {id} twice, or it is one that another member describes."
                )));
            }
            self.additional.push(Extended {
                id,
                critical: x.critical,
                value: message::bytes(&x.value).unwrap_or_default(),
            });
        }
        Ok(())
    }

    pub fn signs_certificates_and_lists(&self) -> bool {
        let both = SIGNS_CERTIFICATES | SIGNS_LISTS;
        self.usage & both == both
    }
    /// True for a certificate that names nobody.
    pub fn names_nobody(&self) -> bool {
        is_empty_name(&self.subject) && self.others.count() == 0
    }
    /// Sets the validity in whole seconds. Both are in nanoseconds.
    pub fn valid(&mut self, start: i128, lifetime: i128) {
        self.not_before = start.div_euclid(SECOND) as i64;
        self.not_after = self.not_before + (lifetime - SECOND).div_euclid(SECOND) as i64;
    }

    fn extensions(&self, authority_key: &[u8]) -> Text<Vec<Extended>> {
        let mut made = Vec::new();
        let mut put = |id: &[i64], critical, value| {
            made.push(Extended {
                id: id.to_vec(),
                critical,
                value,
            });
        };
        if self.usage != 0 {
            let bits = self.usage.reverse_bits().to_be_bytes();
            let bits = if bits[1] == 0 { &bits[..1] } else { &bits[..] };
            let unused = bits[bits.len() - 1].trailing_zeros() as u8;
            put(KEY_USAGE, true, der::bit_string(bits, unused));
        }
        if !self.purposes.is_empty() {
            let all: Vec<_> = self.purposes.iter().map(|id| der::oid(id)).collect();
            put(EXTENDED_USAGE, false, der::sequence(&all));
        }
        if self.has_basic {
            let flag = self.is_ca.then(|| vec![der::BOOLEAN, 1, 0xff]);
            let parts: Vec<_> = flag
                .into_iter()
                .chain(self.length.map(der::count))
                .collect();
            put(BASIC, true, der::sequence(&parts));
        }
        if !self.subject_key.is_empty() {
            let key = der::element(der::OCTETS, &self.subject_key);
            put(SUBJECT_KEY, false, key);
        }
        if !authority_key.is_empty() {
            put(AUTHORITY_KEY, false, key_name(authority_key));
        }
        if !self.ocsp.is_empty() || !self.issuer_urls.is_empty() {
            let one = |method: &[i64], url: &String| {
                der::sequence(&[
                    der::oid(method),
                    der::element(der::context(6), url.as_bytes()),
                ])
            };
            let all = self.ocsp.iter().map(|url| one(OCSP, url));
            let all = all.chain(self.issuer_urls.iter().map(|url| one(ISSUERS, url)));
            put(ACCESS, false, der::sequence(&all.collect::<Vec<_>>()));
        }
        if self.others.count() > 0 {
            let others = &self.others;
            let mut all = Vec::new();
            for (tag, texts) in [(2, &others.dns), (1, &others.emails)] {
                for text in texts {
                    all.push(der::element(der::context(tag), ascii(text)?));
                }
            }
            let address = |a| der::element(der::context(7), &text::octets(a));
            all.extend(others.addresses.iter().copied().map(address));
            for uri in &others.uris {
                all.push(der::element(der::context(6), ascii(&uri.text)?));
            }
            put(
                OTHER_NAMES,
                is_empty_name(&self.subject),
                der::sequence(&all),
            );
        }
        if !self.policies.is_empty() {
            let all = self
                .policies
                .iter()
                .map(|id| der::sequence(&[der::oid(id)]));
            put(POLICIES, false, der::sequence(&all.collect::<Vec<_>>()));
        }
        let Constraints {
            critical,
            permitted,
            excluded,
        } = &self.constraints;
        if permitted.count() + excluded.count() > 0 {
            let parts = [(0, subtrees(permitted)?), (1, subtrees(excluded)?)];
            let parts = parts.into_iter().filter(|(_, trees)| !trees.is_empty());
            let parts = parts.map(|(tag, trees)| der::element(der::within(tag), &trees));
            put(
                CONSTRAINTS,
                *critical,
                der::sequence(&parts.collect::<Vec<_>>()),
            );
        }
        if !self.list_urls.is_empty() {
            let one = |url: &String| {
                let url = der::element(der::context(6), url.as_bytes());
                let name = der::element(der::within(0), &der::element(der::within(0), &url));
                der::sequence(&[name])
            };
            let all: Vec<_> = self.list_urls.iter().map(one).collect();
            put(LISTS, false, der::sequence(&all));
        }
        made.extend(self.additional.iter().cloned());
        Ok(made)
    }

    /// The certificate without a signature, to see that it would be valid.
    pub fn sample(&self) -> Result<Certificate> {
        let extensions = self.extensions(&[]).map_err(not_made)?;
        Certificate::sample(self.subject.clone(), extensions)
    }

    /// Makes the certificate of a key. An issuer with this name and this key
    /// identifier signs it.
    pub fn sign(
        &self,
        issuer: &[u8],
        issuer_key: &[u8],
        public: &Public,
        key: &IssuerKey,
    ) -> Result<Certificate> {
        // One that signs itself needs no name of its key.
        let is_own = self.subject == issuer;
        let authority_key = if is_own { &[] } else { issuer_key };
        let extensions = self.extensions(authority_key).map_err(not_made)?;
        let times = [self.not_before, self.not_after].map(der::time);
        let [Some(start), Some(end)] = times else {
            return Err(not_made(
                "asn1: structure error: cannot represent time as GeneralizedTime".into(),
            ));
        };
        let mut body = vec![
            der::element(der::within(0), &der::count(2)),
            der::unsigned(&self.serial),
            key.algorithm(),
            issuer.to_vec(),
            der::sequence(&[start, end]),
            self.subject.clone(),
            public.written().to_vec(),
        ];
        if !extensions.is_empty() {
            body.push(der::element(der::within(3), &listed(&extensions)));
        }
        Certificate::made(&key.sign(der::sequence(&body))?)
    }
}

fn not_made(why: String) -> Fault {
    wrong(format!("The certificate cannot be made: {why}."))
}

fn ascii(text: &str) -> Text<&[u8]> {
    if text.is_ascii() {
        return Ok(text.as_bytes());
    }
    let shown = quote(text);
    Err(format!("x509: {shown} cannot be encoded as an IA5String"))
}

fn subtrees(trees: &Subtrees) -> Text<Vec<u8>> {
    let mut all = Vec::new();
    let mut put = |tag, value: &[u8]| {
        all.extend(der::sequence(&[der::element(der::context(tag), value)]));
    };
    for name in &trees.dns {
        put(2, ascii(name)?);
    }
    for range in &trees.ranges {
        if is_mapped(&range.address) {
            return Err(
                "x509: IP constraint contained IPv4-mapped IPv6 address with a IPv6 mask".into(),
            );
        }
        put(7, &range.octets());
    }
    for email in &trees.emails {
        put(1, ascii(email)?);
    }
    for uri in &trees.uris {
        put(6, ascii(uri)?);
    }
    Ok(all)
}

/// The identifier of the key of an authority as an extension has it.
fn key_name(key: &[u8]) -> Vec<u8> {
    der::sequence(&[der::element(der::context(0), key)])
}

/// The list of extensions as certificates and requests have it.
pub fn listed(extensions: &[Extended]) -> Vec<u8> {
    let one = |x: &Extended| {
        let mut parts = vec![der::oid(&x.id)];
        if x.critical {
            parts.push(vec![der::BOOLEAN, 1, 0xff]);
        }
        parts.push(der::element(der::OCTETS, &x.value));
        der::sequence(&parts)
    };
    der::sequence(&extensions.iter().map(one).collect::<Vec<_>>())
}

/// Makes the signing request of a subordinate authority.
pub fn request(template: &Template, key: &IssuerKey) -> Result<Vec<u8>> {
    let extensions = template.extensions(&[]).map_err(not_made)?;
    let requested = [1, 2, 840, 113549, 1, 9, 14];
    let attribute = der::sequence(&[der::oid(&requested), der::set(vec![listed(&extensions)])]);
    let attributes = if extensions.is_empty() {
        vec![]
    } else {
        attribute
    };
    key.sign(der::sequence(&[
        der::count(0),
        template.subject.clone(),
        Public::of(key)?.written().to_vec(),
        der::element(der::within(0), &attributes),
    ]))
}

/// A number that no other certificate has, of 20 bytes.
pub fn new_serial(host: &dyn Host) -> Result<Vec<u8>> {
    let mut serial = vec![0; 20];
    host.random(&mut serial)?;
    serial[0] = serial[0] & 0x7f | 0x40; // positive, and never shorter
    Ok(serial)
}

pub struct Revoked {
    pub serial: Vec<u8>,
    /// In seconds.
    pub at: i64,
    /// A code of RFC 5280.
    pub reason: u8,
}

/// A certificate revocation list.
pub struct List {
    pub number: i64,
    pub this_update: i64,
    pub next_update: i64,
    pub entries: Vec<Revoked>,
}

const REASON: &[i64] = &[2, 5, 29, 21];
const NUMBER: &[i64] = &[2, 5, 29, 20];

impl List {
    pub fn sign(&self, issuer: &Certificate, key: &IssuerKey) -> Result<Vec<u8>> {
        let time = |seconds| der::time(seconds).ok_or("a time that no list can have");
        let extended = |id: &[i64], value| Extended {
            id: id.to_vec(),
            critical: false,
            value,
        };
        let entry = |entry: &Revoked| {
            let mut parts = vec![der::unsigned(&entry.serial), time(entry.at)?];
            if entry.reason != 0 {
                let code = der::element(der::ENUMERATED, &[entry.reason]);
                parts.push(listed(&[extended(REASON, code)]));
            }
            Ok::<_, Fault>(der::sequence(&parts))
        };
        let entries = self.entries.iter().map(entry).collect::<Result<Vec<_>>>()?;
        let mut body = vec![
            der::count(1),
            key.algorithm(),
            issuer.subject.clone(),
            time(self.this_update)?,
            time(self.next_update)?,
        ];
        if !entries.is_empty() {
            body.push(der::sequence(&entries));
        }
        let extensions = [
            extended(AUTHORITY_KEY, key_name(&issuer.subject_key)),
            extended(NUMBER, der::count(self.number)),
        ];
        body.push(der::element(der::within(0), &listed(&extensions)));
        key.sign(der::sequence(&body))
    }

    /// Reads a list that the simulator has made.
    pub fn parse(raw: &[u8]) -> Result<Self> {
        Ok(Self::read(raw).ok_or("a stored revocation list")?)
    }
    fn read(raw: &[u8]) -> Option<Self> {
        let mut body = Reader(raw).inner(der::SEQUENCE)?.inner(der::SEQUENCE)?;
        body.number(der::INTEGER)?;
        identifier(&mut body.inner(der::SEQUENCE)?).ok()?;
        body.full(der::SEQUENCE)?;
        let (this_update, next_update) = (body.time()?, body.time()?);
        let mut entries = Vec::new();
        let mut all = body.optional(der::SEQUENCE)?.unwrap_or(Reader(&[]));
        while !all.is_empty() {
            let mut one = all.inner(der::SEQUENCE)?;
            let serial = der::magnitude(one.integer(der::INTEGER)?).to_vec();
            let at = one.time()?;
            let value = |mut x: Reader<'_>| Reader(x.extension(REASON)?).number(der::ENUMERATED);
            let reason = one.optional(der::SEQUENCE)?.and_then(value).unwrap_or(0);
            entries.push(Revoked {
                serial,
                at,
                reason: reason.try_into().ok()?,
            });
        }
        let mut extensions = body.inner(der::within(0))?.inner(der::SEQUENCE)?;
        let number = Reader(extensions.extension(NUMBER)?).number(der::INTEGER)?;
        Some(Self {
            number,
            this_update,
            next_update,
            entries,
        })
    }
}

impl<'a> Reader<'a> {
    /// The value of the extension with this identifier, of those that are left.
    fn extension(&mut self, id: &[i64]) -> Option<&'a [u8]> {
        loop {
            let mut one = self.inner(der::SEQUENCE)?;
            if one.oid()? == id {
                return one.bytes(der::OCTETS);
            }
        }
    }
}

/// A text with one block.
pub fn encode(kind: &str, bytes: &[u8]) -> String {
    pem::encode(kind, bytes)
}
