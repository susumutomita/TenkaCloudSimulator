//! Certificates and signing requests as they are read, and what the API says of
//! them. The refusals are those of crypto/x509.
use super::der::{self, Element, Oid, Reader};
use super::key::{self, Public, Signature, aligned, identifier};
use super::text::{self, Mailbox, Range, Uri, is_domain, quote};
use super::{Text, pem, template};
use crate::front::{Result, wrong};
use crate::privateca::messages::*;
use crate::privateca::{SECOND, moment};
use base64::{Engine, engine::general_purpose::STANDARD};
use openssl::sha::sha256;
use serde_json::{Value, json};
use std::net::IpAddr;

/// The identifier of an extension that other members than additionalExtensions
/// describe.
pub const KEY_USAGE: &[i64] = &[2, 5, 29, 15];
pub const EXTENDED_USAGE: &[i64] = &[2, 5, 29, 37];
pub const BASIC: &[i64] = &[2, 5, 29, 19];
pub const SUBJECT_KEY: &[i64] = &[2, 5, 29, 14];
pub const AUTHORITY_KEY: &[i64] = &[2, 5, 29, 35];
pub const ACCESS: &[i64] = &[1, 3, 6, 1, 5, 5, 7, 1, 1];
pub const OTHER_NAMES: &[i64] = &[2, 5, 29, 17];
pub const POLICIES: &[i64] = &[2, 5, 29, 32];
pub const CONSTRAINTS: &[i64] = &[2, 5, 29, 30];
pub const LISTS: &[i64] = &[2, 5, 29, 31];
const ISSUER_NAMES: &[i64] = &[2, 5, 29, 18];

pub const OCSP: &[i64] = &[1, 3, 6, 1, 5, 5, 7, 48, 1];
pub const ISSUERS: &[i64] = &[1, 3, 6, 1, 5, 5, 7, 48, 2];
const REQUESTED: &[i64] = &[1, 2, 840, 113549, 1, 9, 14];

/// So that the rules of a pool for those members hold.
pub fn is_own(id: &[i64]) -> bool {
    [
        KEY_USAGE,
        EXTENDED_USAGE,
        BASIC,
        SUBJECT_KEY,
        AUTHORITY_KEY,
        ACCESS,
        OTHER_NAMES,
        POLICIES,
        CONSTRAINTS,
        LISTS,
        ISSUER_NAMES,
    ]
    .contains(&id)
}

/// The usages of a key by their bit.
pub const USAGES: [fn(&mut BaseKeyUsage) -> &mut bool; 9] = [
    |u| &mut u.digital_signature,
    |u| &mut u.content_commitment,
    |u| &mut u.key_encipherment,
    |u| &mut u.data_encipherment,
    |u| &mut u.key_agreement,
    |u| &mut u.cert_sign,
    |u| &mut u.crl_sign,
    |u| &mut u.encipher_only,
    |u| &mut u.decipher_only,
];
pub const SIGNS_CERTIFICATES: u16 = 1 << 5;
pub const SIGNS_LISTS: u16 = 1 << 6;

/// The extended usages with a member of their own, by the last number of their
/// identifier.
type Extended6 = [(i64, fn(&mut ExtendedKeyUsage) -> &mut bool); 6];
pub const PURPOSES: Extended6 = [
    (1, |u| &mut u.server_auth),
    (2, |u| &mut u.client_auth),
    (3, |u| &mut u.code_signing),
    (4, |u| &mut u.email_protection),
    (8, |u| &mut u.time_stamping),
    (9, |u| &mut u.ocsp_signing),
];
pub const fn purpose(number: i64) -> [i64; 9] {
    [1, 3, 6, 1, 5, 5, 7, 3, number]
}

/// The attributes with a member of their own in a subject, in the order in which
/// the simulator writes them: Google documents none. Their identifiers begin
/// with 2.5.4.
type Attribute8 = [(&'static str, i64, fn(&mut Subject) -> &mut String); 8];
pub const ATTRIBUTES: Attribute8 = [
    ("COUNTRY_CODE", 6, |s| &mut s.country),
    ("PROVINCE", 8, |s| &mut s.province),
    ("LOCALITY", 7, |s| &mut s.locality),
    ("STREET_ADDRESS", 9, |s| &mut s.street),
    ("POSTAL_CODE", 17, |s| &mut s.postal_code),
    ("ORGANIZATION", 10, |s| &mut s.organization),
    ("ORGANIZATIONAL_UNIT", 11, |s| &mut s.unit),
    ("COMMON_NAME", 3, |s| &mut s.common_name),
];

#[derive(Clone, Debug, PartialEq)]
pub struct Extended {
    pub id: Oid,
    pub critical: bool,
    pub value: Vec<u8>,
}

/// The alternative names of a subject.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Others {
    pub dns: Vec<String>,
    pub emails: Vec<String>,
    pub addresses: Vec<IpAddr>,
    pub uris: Vec<Uri>,
}
impl Others {
    pub fn count(&self) -> usize {
        self.dns.len() + self.emails.len() + self.addresses.len() + self.uris.len()
    }
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Subtrees {
    pub dns: Vec<String>,
    pub ranges: Vec<Range>,
    pub emails: Vec<String>,
    pub uris: Vec<String>,
}
impl Subtrees {
    pub fn count(&self) -> usize {
        self.dns.len() + self.ranges.len() + self.emails.len() + self.uris.len()
    }
}
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Constraints {
    pub critical: bool,
    pub permitted: Subtrees,
    pub excluded: Subtrees,
}

#[derive(Clone, Debug, Default)]
pub struct Certificate {
    pub raw: Vec<u8>,
    signed: Vec<u8>,
    algorithm: Signature,
    signature: Vec<u8>,
    pub version: i64,
    /// Without zeros before it.
    pub serial: Vec<u8>,
    pub issuer: Vec<u8>,
    pub subject: Vec<u8>,
    /// In seconds.
    pub not_before: i64,
    pub not_after: i64,
    pub public: Public,
    pub extensions: Vec<Extended>,
    pub usage: u16,
    pub has_basic: bool,
    pub is_ca: bool,
    /// The most authorities between this one and a certificate at the end of a
    /// chain. It is -1 when there is no limit.
    pub length: i64,
    purposes: Vec<Oid>,
    /// As they are in the certificate: a number may have any size.
    pub policies: Vec<Vec<u8>>,
    pub mappings: Vec<[Vec<u8>; 2]>,
    /// After how many certificates a policy is needed, mappings do not count, and
    /// the policy for any does not count.
    pub explicit: Option<i64>,
    pub unmapped: Option<i64>,
    pub no_any: Option<i64>,
    ocsp: Vec<String>,
    issuer_urls: Vec<String>,
    list_urls: Vec<String>,
    pub others: Others,
    pub constraints: Option<Constraints>,
    pub subject_key: Vec<u8>,
    pub authority_key: Vec<u8>,
}

/// The first certificate of some bytes.
fn first(bytes: &[u8]) -> Text<Certificate> {
    let raw = Reader(bytes).full(der::SEQUENCE);
    let raw = raw.ok_or("x509: malformed certificate")?;
    let mut whole = Reader(raw)
        .inner(der::SEQUENCE)
        .ok_or("x509: malformed certificate")?;
    let signed = whole
        .full(der::SEQUENCE)
        .ok_or("x509: malformed tbs certificate")?;
    let mut body = Reader(signed)
        .inner(der::SEQUENCE)
        .ok_or("x509: malformed tbs certificate")?;

    let version = body
        .optional(der::within(0))
        .ok_or("x509: malformed version")?;
    let version = match version {
        Some(mut v) => v.number(der::INTEGER).ok_or("x509: malformed version")?,
        None => 0,
    };
    if version < 0 {
        return Err("x509: malformed version".into());
    }
    if version > 2 {
        return Err("x509: invalid version".into());
    }
    let serial = body
        .integer(der::INTEGER)
        .ok_or("x509: malformed serial number")?;
    if serial[0] & 0x80 != 0 {
        return Err("x509: negative serial number".into());
    }
    let broken = "x509: malformed signature algorithm identifier";
    let mut inner = body.inner(der::SEQUENCE).ok_or(broken)?;
    let outer = whole
        .inner(der::SEQUENCE)
        .ok_or("x509: malformed algorithm identifier")?;
    if outer.0 != inner.0 {
        return Err("x509: inner and outer signature algorithm identifiers don't match".into());
    }
    let (id, parameters) = identifier(&mut inner)?;
    let issuer = body.full(der::SEQUENCE).ok_or("x509: malformed issuer")?;
    names(issuer)?;
    let mut validity = body
        .inner(der::SEQUENCE)
        .ok_or("x509: malformed validity")?;
    let (not_before, not_after) = (time(&mut validity)?, time(&mut validity)?);
    let subject = body.full(der::SEQUENCE).ok_or("x509: malformed issuer")?;
    names(subject)?;
    let public = Public::read(body.full(der::SEQUENCE).ok_or("x509: malformed spki")?)?;
    let mut made = Certificate {
        raw: raw.to_vec(),
        signed: signed.to_vec(),
        algorithm: Signature::read(&id, parameters),
        version: version + 1,
        serial: der::magnitude(serial).to_vec(),
        issuer: issuer.to_vec(),
        subject: subject.to_vec(),
        not_before,
        not_after,
        public,
        ..Certificate::default()
    };
    if version > 0 {
        body.optional(der::context(1))
            .ok_or("x509: malformed issuerUniqueID")?;
        body.optional(der::context(2))
            .ok_or("x509: malformed subjectUniqueID")?;
    }
    if version == 2
        && let Some(mut given) = body
            .optional(der::within(3))
            .ok_or("x509: malformed extensions")?
    {
        made.extensions = extensions(
            given
                .inner(der::SEQUENCE)
                .ok_or("x509: malformed extensions")?,
        )?;
        for (i, x) in made.extensions.iter().enumerate() {
            if made.extensions[..i].iter().any(|before| before.id == x.id) {
                let id = quote(&dotted(&x.id));
                return Err(format!(
                    "x509: certificate contains duplicate extension with OID {id}"
                ));
            }
        }
        made.read_extensions()?;
    }
    let (signature, unused) = whole.bits().ok_or("x509: malformed signature")?;
    made.signature = aligned(signature, unused);
    Ok(made)
}

fn time(from: &mut Reader<'_>) -> Text<i64> {
    let kind = match from.0.first() {
        Some(&der::UTC_TIME) => "UTCTime",
        Some(&der::TIME) => "GeneralizedTime",
        _ => return Err("x509: unsupported time format".into()),
    };
    from.time().ok_or_else(|| format!("x509: malformed {kind}"))
}

fn extensions(mut all: Reader<'_>) -> Text<Vec<Extended>> {
    let mut found = Vec::new();
    while !all.is_empty() {
        let mut one = all
            .inner(der::SEQUENCE)
            .ok_or("x509: malformed extension")?;
        let id = one.oid().ok_or("x509: malformed extension OID field")?;
        let critical = one.next_is(der::BOOLEAN);
        let critical = critical
            && one
                .flag()
                .ok_or("x509: malformed extension critical field")?;
        let value = one
            .bytes(der::OCTETS)
            .ok_or("x509: malformed extension value field")?;
        found.push(Extended {
            id,
            critical,
            value: value.to_vec(),
        });
    }
    Ok(found)
}

pub fn dotted(id: &[i64]) -> String {
    id.iter().map(i64::to_string).collect::<Vec<_>>().join(".")
}

/// The attributes of a name, by its parts.
pub fn names(raw: &[u8]) -> Text<Vec<Vec<(Oid, String)>>> {
    let broken = "x509: invalid RDNSequence";
    let mut rest = Reader(raw).inner(der::SEQUENCE).ok_or(broken)?;
    let mut parts = Vec::new();
    while !rest.is_empty() {
        let mut set = rest.inner(der::SET).ok_or(broken)?;
        let mut part = Vec::new();
        while !set.is_empty() {
            let one = set.inner(der::SEQUENCE);
            let mut one = one.ok_or_else(|| format!("{broken}: invalid attribute"))?;
            let kind = one
                .oid()
                .ok_or_else(|| format!("{broken}: invalid attribute type"))?;
            let value = one.any().ok_or("invalid ASN.1 element").and_then(value);
            let value = value.map_err(|why| format!("{broken}: invalid attribute value: {why}"))?;
            part.push((kind, value));
        }
        parts.push(part);
    }
    Ok(parts)
}

/// The text of a value in a name.
fn value(given: Element<'_>) -> std::result::Result<String, &'static str> {
    let text = given.content;
    let plain = |is_right: bool, why| {
        let text = is_right.then(|| std::str::from_utf8(text).ok()).flatten();
        text.map(str::to_owned).ok_or(why)
    };
    match given.tag {
        der::UTF8 => plain(true, "invalid UTF-8 string"),
        der::PRINTABLE => {
            let is_part = |b: &u8| b.is_ascii_alphanumeric() || b" '()+,-./:=?*&".contains(b);
            plain(text.iter().all(is_part), "invalid PrintableString")
        }
        der::IA5 => plain(text.is_ascii(), "invalid IA5String"),
        der::NUMERIC => {
            let is_part = |b: &u8| b.is_ascii_digit() || *b == b' ';
            plain(text.iter().all(is_part), "invalid NumericString")
        }
        // T.61 is read as Latin-1, as everyone does.
        der::T61 => Ok(text.iter().map(|b| char::from(*b)).collect()),
        der::BMP => {
            let broken = "invalid BMPString";
            let text = text.strip_suffix(&[0, 0]).unwrap_or(text);
            let (units, []) = text.as_chunks::<2>() else {
                return Err(broken);
            };
            let one = |unit: &[u8; 2]| {
                let point = u32::from(u16::from_be_bytes(*unit));
                let is_right = point < 0xfffe && !(0xfdd0..=0xfdef).contains(&point);
                char::from_u32(point).filter(|_| is_right).ok_or(broken)
            };
            units.iter().map(one).collect()
        }
        der::INTEGER => {
            let number = Reader(given.full).number(der::INTEGER);
            number.map(|n| n.to_string()).ok_or("invalid ASN.1 integer")
        }
        der::OID => {
            let id = der::numbers(text);
            id.map(|id| dotted(&id))
                .ok_or("invalid ASN.1 OBJECT IDENTIFIER")
        }
        _ => Err("unsupported type"),
    }
}

/// Reads the certificates that follow each other.
pub fn parse_all(mut bytes: &[u8]) -> Result<Vec<Certificate>> {
    let mut all = Vec::new();
    while !bytes.is_empty() {
        let one = first(bytes)?;
        bytes = &bytes[one.raw.len()..];
        all.push(one);
    }
    Ok(all)
}

/// Reads one certificate that a caller gives.
pub fn decode_certificate(text: &str) -> Result<Certificate> {
    let block = key::one_block(text, &["CERTIFICATE"])?;
    let read = first(&block.bytes).and_then(|one| {
        if one.raw.len() != block.bytes.len() {
            return Err("x509: trailing data".into());
        }
        Ok(one)
    });
    let one = read.map_err(|why| wrong(format!("The certificate cannot be read: {why}.")))?;
    // The time to check a signature grows with the size of the key.
    key::check_key(&one.public, &[])?;
    one.check_constraints()?;
    Ok(one)
}

pub fn encode_chain(chain: &[Certificate]) -> Value {
    let one = |c: &Certificate| pem::encode("CERTIFICATE", &c.raw);
    chain.iter().map(one).collect::<Vec<_>>().into()
}

impl Certificate {
    pub fn extension(&self, id: &[i64]) -> Option<&Extended> {
        self.extensions.iter().find(|x| x.id == id)
    }
    pub fn hex_serial(&self) -> String {
        super::hex(&self.serial)
    }
    /// Checks that the key of another certificate signed this one.
    pub fn is_signed(&self, issuer: &Public) -> Text<()> {
        self.algorithm
            .check(&self.signed, &self.signature, issuer, false)
    }

    /// Reads the values of the extensions into the other fields.
    pub fn read_extensions(&mut self) -> Text<()> {
        for x in std::mem::take(&mut self.extensions) {
            self.read_extension(&x)?;
            self.extensions.push(x);
        }
        Ok(())
    }

    fn read_extension(&mut self, x: &Extended) -> Text<()> {
        let mut value = Reader(&x.value);
        match &x.id[..] {
            KEY_USAGE => {
                let (bits, _) = value.bits().ok_or("x509: invalid key usage")?;
                let is_set = |i: &usize| bits.get(i / 8).is_some_and(|b| b << (i % 8) & 0x80 != 0);
                self.usage = (0..9).filter(is_set).map(|i| 1 << i).sum();
            }
            BASIC => {
                let broken = "x509: invalid basic constraints";
                let mut value = value.inner(der::SEQUENCE).ok_or(broken)?;
                self.has_basic = true;
                self.is_ca = value.next_is(der::BOOLEAN) && value.flag().ok_or(broken)?;
                self.length = -1;
                if value.next_is(der::INTEGER) {
                    let length = value.number(der::INTEGER).filter(|n| *n >= 0);
                    self.length = length.ok_or(broken)?;
                }
            }
            OTHER_NAMES => self.others = other_names(value)?,
            CONSTRAINTS => self.constraints = Some(constraints(x)?),
            LISTS => {
                let broken = "x509: invalid CRL distribution point";
                let mut all = value.inner(der::SEQUENCE);
                let all = all
                    .as_mut()
                    .ok_or("x509: invalid CRL distribution points")?;
                while !all.is_empty() {
                    let mut point = all.inner(der::SEQUENCE).ok_or(broken)?;
                    let Some(mut name) = point.optional(der::within(0)).ok_or(broken)? else {
                        continue;
                    };
                    let mut urls = name.inner(der::within(0)).ok_or(broken)?;
                    while urls.next_is(der::context(6)) {
                        let url = urls.bytes(der::context(6)).ok_or(broken)?;
                        self.list_urls.push(lossy(url));
                    }
                }
            }
            AUTHORITY_KEY => self.authority_key = authority_key(x)?,
            SUBJECT_KEY => {
                if x.critical {
                    return Err("x509: subject key identifier incorrectly marked critical".into());
                }
                let key = value.bytes(der::OCTETS);
                self.subject_key = key.ok_or("x509: invalid subject key identifier")?.to_vec();
            }
            EXTENDED_USAGE => {
                let broken = "x509: invalid extended key usages";
                let mut all = value.inner(der::SEQUENCE).ok_or(broken)?;
                while !all.is_empty() {
                    self.purposes.push(all.oid().ok_or(broken)?);
                }
            }
            POLICIES => {
                let broken = "x509: invalid certificate policies";
                let mut all = value.inner(der::SEQUENCE).ok_or(broken)?;
                while !all.is_empty() {
                    let id = all
                        .inner(der::SEQUENCE)
                        .and_then(|mut one| one.bytes(der::OID));
                    let id = id.filter(|id| is_id(id) && !self.policies.iter().any(|p| p == id));
                    self.policies.push(id.ok_or(broken)?.to_vec());
                }
            }
            [2, 5, 29, 33] => {
                let broken = "x509: invalid policy mappings extension";
                let mut all = value.inner(der::SEQUENCE).ok_or(broken)?;
                while !all.is_empty() {
                    let mut pair = all.inner(der::SEQUENCE).ok_or(broken)?;
                    let mut next = || Some(pair.bytes(der::OID)?.to_vec());
                    let pair = [next().ok_or(broken)?, next().ok_or(broken)?];
                    self.mappings.push(pair);
                }
            }
            [2, 5, 29, 36] => {
                let broken = "x509: invalid policy constraints extension";
                let mut value = value.inner(der::SEQUENCE).ok_or(broken)?;
                for (number, field) in [(0, &mut self.explicit), (1, &mut self.unmapped)] {
                    if value.next_is(der::context(number)) {
                        *field = Some(value.number(der::context(number)).ok_or(broken)?);
                    }
                }
            }
            [2, 5, 29, 54] => {
                let number = value.number(der::INTEGER);
                self.no_any = Some(number.ok_or("x509: invalid inhibit any policy extension")?);
            }
            ACCESS => {
                if x.critical {
                    return Err("x509: authority info access incorrectly marked critical".into());
                }
                let broken = "x509: invalid authority info access";
                let mut all = value.inner(der::SEQUENCE).ok_or(broken)?;
                while !all.is_empty() {
                    let mut one = all.inner(der::SEQUENCE).ok_or(broken)?;
                    let method = one.oid().ok_or(broken)?;
                    if !one.next_is(der::context(6)) {
                        continue;
                    }
                    let url = lossy(one.bytes(der::context(6)).ok_or(broken)?);
                    match &method[..] {
                        OCSP => self.ocsp.push(url),
                        ISSUERS => self.issuer_urls.push(url),
                        _ => {}
                    }
                }
            }
            _ => {}
        }
        Ok(())
    }

    /// Refuses name constraints that are skipped above: a copy of the
    /// certificate would not have them, and nothing would hold to them.
    pub fn check_constraints(&self) -> Result<()> {
        let (Some(x), Some(read)) = (self.extension(CONSTRAINTS), &self.constraints) else {
            return Ok(());
        };
        let mut given = 0;
        let mut is_right = true;
        let mut lists = Reader(&x.value).inner(der::SEQUENCE).unwrap_or(Reader(&[]));
        while let Some(mut list) = lists.any().map(|l| Reader(l.content)) {
            while let Some(tree) = list.any() {
                given += 1;
                // After the name of a subtree there can be distances.
                is_right &= is_single(tree.content);
            }
        }
        if !is_right || given != read.permitted.count() + read.excluded.count() {
            return Err(wrong(
                "The simulator takes DNS names, IP addresses, e-mail addresses and URIs as name constraints.",
            ));
        }
        Ok(())
    }

    /// Refuses the extensions of a signing request of which the certificate
    /// would silently not have a part, because the simulator or the API has no
    /// place for it.
    fn check_whole(&self) -> Result<()> {
        let urls = || {
            Err(wrong(
                "A signing request can ask for URLs of OCSP servers, but not for names of the issuer or for other URLs. userDefinedAccessUrls of the authority has those of its certificate and revocation lists.",
            ))
        };
        for x in &self.extensions {
            let mut items = Vec::new();
            let mut list = Reader(&x.value).inner(der::SEQUENCE).unwrap_or(Reader(&[]));
            while let Some(item) = list.any() {
                items.push(item);
            }
            match &x.id[..] {
                ISSUER_NAMES | LISTS => return urls(),
                ACCESS if items.len() != self.ocsp.len() => return urls(),
                OTHER_NAMES if items.len() != self.others.count() => {
                    return Err(wrong(
                        "The simulator takes DNS names, e-mail addresses, IP addresses and URIs as subject alternative names.",
                    ));
                }
                POLICIES => {
                    let is_right = self.policies.iter().all(|id| der::numbers(id).is_some());
                    if !is_right || !items.iter().all(|item| is_single(item.content)) {
                        return Err(wrong(
                            "A policy of a signing request must be an ID without qualifiers, with numbers of at most 31 bits.",
                        ));
                    }
                }
                _ => {}
            }
        }
        self.check_constraints()
    }

    /// The config of which a certificate like this would be the result.
    fn config(&self, is_sequence: bool) -> Result<CertificateConfig> {
        let others = (self.others.count() > 0).then(|| SubjectAltNames {
            dns: self.others.dns.clone(),
            emails: self.others.emails.clone(),
            addresses: self
                .others
                .addresses
                .iter()
                .map(IpAddr::to_string)
                .collect(),
            uris: self
                .others
                .uris
                .iter()
                .map(|uri| uri.text.clone())
                .collect(),
        });
        Ok(CertificateConfig {
            x509: Some(self.parameters()),
            key: None,
            subject: SubjectConfig {
                subject: subject(names(&self.subject)?, is_sequence),
                other_names: others,
            },
        })
    }

    fn parameters(&self) -> X509Parameters {
        let object = |id: &[i64]| ObjectId { path: id.to_vec() };
        let (mut p, mut usage) = (X509Parameters::default(), KeyUsage::default());
        for x in &self.extensions {
            match &x.id[..] {
                KEY_USAGE => {
                    let mut base = BaseKeyUsage::default();
                    for (i, member) in USAGES.iter().enumerate() {
                        *member(&mut base) = self.usage & 1 << i != 0;
                    }
                    usage.base = Some(base);
                }
                EXTENDED_USAGE => {
                    let mut extended = ExtendedKeyUsage::default();
                    for id in &self.purposes {
                        match PURPOSES.iter().find(|(number, _)| *id == purpose(*number)) {
                            Some((_, member)) => *member(&mut extended) = true,
                            None => usage.unknown.push(object(id)),
                        }
                    }
                    usage.extended = Some(extended);
                }
                BASIC => {
                    p.authority = Some(CaOptions {
                        is_ca: Some(self.is_ca),
                        length: (self.length >= 0).then_some(self.length),
                    });
                }
                POLICIES => {
                    let ids = self.policies.iter().filter_map(|id| der::numbers(id));
                    p.policies = ids.map(|path| ObjectId { path }).collect();
                }
                CONSTRAINTS => p.constraints = self.constraints.as_ref().map(described),
                id if !is_own(id) => p.additional.push(Extension {
                    critical: x.critical,
                    id: object(id),
                    value: STANDARD.encode(&x.value),
                }),
                _ => {}
            }
        }
        p.ocsp = self.ocsp.clone();
        p.usage = (usage.base.is_some() || usage.extended.is_some()).then_some(usage);
        p
    }
}

fn described(c: &Constraints) -> NameConstraints {
    let texts = |ranges: &[Range]| ranges.iter().map(Range::to_string).collect();
    NameConstraints {
        critical: c.critical,
        permitted_dns: c.permitted.dns.clone(),
        excluded_dns: c.excluded.dns.clone(),
        permitted_ips: texts(&c.permitted.ranges),
        excluded_ips: texts(&c.excluded.ranges),
        permitted_emails: c.permitted.emails.clone(),
        excluded_emails: c.excluded.emails.clone(),
        permitted_uris: c.permitted.uris.clone(),
        excluded_uris: c.excluded.uris.clone(),
    }
}

/// A distinguished name as the message of the API. Only a sequence can say the
/// order of the parts, or that one appears twice.
fn subject(parts: Vec<Vec<(Oid, String)>>, mut is_sequence: bool) -> Option<Subject> {
    if parts.is_empty() {
        return None;
    }
    let (mut plain, mut full) = (Subject::default(), Subject::default());
    for part in parts {
        is_sequence |= part.len() != 1;
        let mut attributes = Vec::new();
        for (id, value) in part {
            let known = ATTRIBUTES
                .iter()
                .find(|(_, number, _)| id == [2, 5, 4, *number]);
            let mut one = Attribute {
                value,
                ..Attribute::default()
            };
            if let Some((kind, _, member)) = known {
                let member = member(&mut plain);
                is_sequence |= !member.is_empty();
                member.clone_from(&one.value);
                one.kind = (*kind).into();
            } else {
                is_sequence = true;
                one.id = Some(ObjectId { path: id });
            }
            attributes.push(one);
        }
        full.sequence.push(Names { attributes });
    }
    Some(if is_sequence { full } else { plain })
}

/// Whether the bytes are one element.
fn is_single(bytes: &[u8]) -> bool {
    let mut rest = Reader(bytes);
    rest.any().is_some() && rest.is_empty()
}

/// Whether the bytes are numbers of any size.
fn is_id(bytes: &[u8]) -> bool {
    let is_start = |i: usize| i == 0 || bytes[i - 1] & 0x80 == 0;
    bytes.last().is_some_and(|b| b & 0x80 == 0)
        && !(0..bytes.len()).any(|i| is_start(i) && bytes[i] == 0x80)
}

fn lossy(text: &[u8]) -> String {
    String::from_utf8_lossy(text).into_owned()
}

fn authority_key(x: &Extended) -> Text<Vec<u8>> {
    if x.critical {
        return Err("x509: authority key identifier incorrectly marked critical".into());
    }
    let broken = "x509: invalid authority key identifier";
    let mut value = Reader(&x.value).inner(der::SEQUENCE).ok_or(broken)?;
    let key = value.optional(der::context(0)).ok_or(broken)?;
    Ok(key.map_or_else(Vec::new, |key| key.0.to_vec()))
}

fn other_names(mut value: Reader<'_>) -> Text<Others> {
    let all = value.inner(der::SEQUENCE);
    let mut all = all.ok_or("x509: invalid subject alternative names")?;
    let mut found = Others::default();
    while !all.is_empty() {
        let one = all.any().ok_or("x509: invalid subject alternative name")?;
        let text = |kind: &str| {
            let text = std::str::from_utf8(one.content)
                .ok()
                .filter(|t| t.is_ascii());
            Ok::<_, String>(
                text.ok_or_else(|| format!("x509: SAN {kind} is malformed"))?
                    .to_owned(),
            )
        };
        match one.tag ^ 0x80 {
            1 => found.emails.push(text("rfc822Name")?),
            2 => found.dns.push(text("dNSName")?),
            6 => {
                let text = text("uniformResourceIdentifier")?;
                let failed = |why: &str| format!("x509: cannot parse URI {}: {why}", quote(&text));
                let uri = Uri::parse(&text).map_err(|why| failed(&why))?;
                if !is_domain(&uri.host, false) {
                    return Err(failed("invalid domain"));
                }
                found.uris.push(uri);
            }
            7 => {
                let address = text::from_octets(one.content);
                let length = one.content.len();
                let address = address
                    .ok_or_else(|| format!("x509: cannot parse IP address of length {length}"))?;
                if text::is_mapped(&address) {
                    return Err("x509: SAN iPAddress contains IPv4-mapped IPv6 address".into());
                }
                found.addresses.push(address);
            }
            _ => {}
        }
    }
    Ok(found)
}

fn constraints(x: &Extended) -> Text<Constraints> {
    let broken = "x509: invalid NameConstraints extension";
    let mut outer = Reader(&x.value);
    let mut value = outer.inner(der::SEQUENCE).ok_or(broken)?;
    let permitted = value.optional(der::within(0)).ok_or(broken)?;
    let excluded = value.optional(der::within(1)).ok_or(broken)?;
    if !outer.is_empty() || !value.is_empty() {
        return Err(broken.into());
    }
    let (permitted, excluded) = (
        permitted.unwrap_or(Reader(&[])),
        excluded.unwrap_or(Reader(&[])),
    );
    if permitted.is_empty() && excluded.is_empty() {
        return Err("x509: empty name constraints extension".into());
    }
    Ok(Constraints {
        critical: x.critical,
        permitted: subtrees(permitted)?,
        excluded: subtrees(excluded)?,
    })
}

fn subtrees(mut all: Reader<'_>) -> Text<Subtrees> {
    let broken = "x509: invalid NameConstraints extension";
    let mut found = Subtrees::default();
    while !all.is_empty() {
        let one = all.inner(der::SEQUENCE).and_then(|mut one| one.any());
        let one = one.ok_or(broken)?;
        let text = || {
            let text = lossy(one.content);
            if !text.is_ascii() {
                let shown = quote(&text);
                return Err(format!(
                    "x509: invalid constraint value: x509: {shown} cannot be encoded as an IA5String"
                ));
            }
            Ok(text)
        };
        let failed = |kind: &str, text: &str| {
            format!("x509: failed to parse {kind} constraint {}", quote(text))
        };
        match one.tag {
            0x82 => {
                let text = text()?;
                if !is_domain(&text, true) {
                    return Err(failed("dnsName", &text));
                }
                found.dns.push(text);
            }
            0x81 => {
                let text = text()?;
                let is_right = if text.contains('@') {
                    Mailbox::parse(&text).is_some()
                } else {
                    is_domain(&text, true)
                };
                if !is_right {
                    return Err(failed("rfc822Name", &text));
                }
                found.emails.push(text);
            }
            0x86 => {
                let text = text()?;
                if text::address(&text).is_some() {
                    return Err(failed("URI", &text) + ": cannot be IP address");
                }
                if !is_domain(&text, true) {
                    return Err(failed("URI", &text));
                }
                found.uris.push(text);
            }
            0x87 => {
                let length = one.content.len();
                if length != 8 && length != 32 {
                    return Err(format!(
                        "x509: IP constraint contained value of length {length}"
                    ));
                }
                let Some((address, bits)) = Range::from_octets(one.content) else {
                    let mask = super::hex(&one.content[length / 2..]);
                    return Err(format!("x509: IP constraint contained invalid mask {mask}"));
                };
                if text::is_mapped(&address) {
                    return Err("x509: IP constraint contained IPv4-mapped IPv6 address".into());
                }
                found.ranges.push(Range { address, bits });
            }
            _ => {}
        }
    }
    Ok(found)
}

/// What the API says of a certificate.
pub fn description(c: &Certificate) -> Result<Value> {
    let config = c.config(false)?;
    let at = |seconds: i64| moment::stamp(i128::from(seconds) * SECOND);
    let key = |id: &[u8]| json!({"keyId": super::hex(id)});
    let public = pem::encode("PUBLIC KEY", &c.public.info);
    let mut reply = json!({
        "subjectDescription": {
            "subject": config.subject.subject, "subjectAltName": config.subject.other_names,
            "hexSerialNumber": c.hex_serial(), "notBeforeTime": at(c.not_before), "notAfterTime": at(c.not_after),
            "lifetime": format!("{}s", c.not_after - c.not_before + 1),
        },
        "x509Description": config.x509,
        "publicKey": {"format": "PEM", "key": STANDARD.encode(public.as_bytes())},
        "subjectKeyId": key(&c.subject_key),
        "certFingerprint": {"sha256Hash": super::hex(&sha256(&c.raw))},
        "tbsCertificateDigest": super::hex(&sha256(&c.signed)),
    });
    if !c.authority_key.is_empty() {
        reply["authorityKeyId"] = key(&c.authority_key);
    }
    if !c.list_urls.is_empty() {
        reply["crlDistributionPoints"] = c.list_urls.clone().into();
    }
    if !c.issuer_urls.is_empty() {
        reply["aiaIssuingCertificateUrls"] = c.issuer_urls.clone().into();
    }
    Ok(reply)
}

/// A signing request.
#[derive(Debug)]
pub struct Request {
    pub subject: Vec<u8>,
    pub public: Public,
    pub extensions: Vec<Extended>,
    signed: Vec<u8>,
    algorithm: Signature,
    signature: Vec<u8>,
}

/// The extensions in an attribute of a request. Another attribute, or one that
/// cannot be read, is passed over.
fn requested<'a>(attribute: &Element<'a>) -> Option<&'a [u8]> {
    let mut one = Reader(attribute.content);
    if attribute.tag != der::SEQUENCE || one.oid()? != REQUESTED {
        return None;
    }
    let mut values = one.inner(der::SET)?;
    let first = values.any()?.full;
    while !values.is_empty() {
        values.any()?;
    }
    Some(first)
}

pub fn parse_request(bytes: &[u8]) -> Text<Request> {
    let broken = "x509: malformed certificate request";
    let mut rest = Reader(bytes);
    let mut whole = rest.inner(der::SEQUENCE).ok_or(broken)?;
    let signed = whole.full(der::SEQUENCE).ok_or(broken)?;
    let mut body = Reader(signed).inner(der::SEQUENCE).ok_or(broken)?;
    let mut algorithm = whole.inner(der::SEQUENCE).ok_or(broken)?;
    let (id, parameters) = identifier(&mut algorithm)?;
    let (signature, unused) = whole.bits().ok_or(broken)?;
    if !rest.is_empty() {
        return Err("asn1: syntax error: trailing data".into());
    }
    body.number(der::INTEGER).ok_or(broken)?;
    let subject = body.full(der::SEQUENCE).ok_or(broken)?;
    let public = Public::read(body.full(der::SEQUENCE).ok_or(broken)?)?;
    let mut attributes = body.inner(der::within(0)).ok_or(broken)?;
    names(subject)?;
    let mut found: Vec<Extended> = Vec::new();
    while !attributes.is_empty() {
        let Some(value) = requested(&attributes.any().ok_or(broken)?) else {
            continue;
        };
        for x in extensions(Reader(value).inner(der::SEQUENCE).ok_or(broken)?)? {
            if found.iter().any(|before| before.id == x.id) {
                return Err(
                    "x509: certificate request contains duplicate requested extensions".into(),
                );
            }
            found.push(x);
        }
    }
    if let Some(names) = found.iter().find(|x| x.id == OTHER_NAMES) {
        other_names(Reader(&names.value))?;
    }
    Ok(Request {
        subject: subject.to_vec(),
        public,
        extensions: found,
        signed: signed.to_vec(),
        algorithm: Signature::read(&id, parameters),
        signature: aligned(signature, unused),
    })
}

impl Request {
    /// Reads a request, of which the signature shows that its author has the
    /// private key.
    pub fn decode(text: &str) -> Result<Self> {
        let block = key::one_block(text, &[key::REQUEST, key::OLD_REQUEST])?;
        let failed = |why| {
            wrong(format!(
                "The certificate signing request is not valid: {why}."
            ))
        };
        let request = parse_request(&block.bytes).map_err(failed)?;
        key::check_key(&request.public, &[])?;
        let Self {
            algorithm, signed, ..
        } = &request;
        let is_right = algorithm.check(signed, &request.signature, &request.public, true);
        is_right.map_err(failed)?;
        Ok(request)
    }

    /// What the request asks for, without its key.
    pub fn config(&self, is_sequence: bool) -> Result<CertificateConfig> {
        let asked = Certificate::sample(self.subject.clone(), self.extensions.clone())?;
        asked.check_whole()?;
        asked.config(is_sequence)
    }
}

impl Certificate {
    /// A certificate with this subject and these extensions, which nobody signs.
    pub fn sample(subject: Vec<u8>, extensions: Vec<Extended>) -> Result<Self> {
        let mut made = Self {
            subject,
            extensions,
            ..Self::default()
        };
        // What the identifiers cannot hold shows only when they are read again.
        let written = template::listed(&made.extensions);
        let all = Reader(&written).inner(der::SEQUENCE).unwrap_or(Reader(&[]));
        let read = names(&made.subject)
            .and_then(|_| self::extensions(all))
            .and_then(|_| made.read_extensions());
        read.map_err(|why| wrong(format!("The certificate would not be valid: {why}.")))?;
        Ok(made)
    }
    /// Reads what the simulator itself has signed.
    pub fn made(raw: &[u8]) -> Result<Self> {
        first(raw).map_err(|why| wrong(format!("The certificate would not be valid: {why}.")))
    }
}
