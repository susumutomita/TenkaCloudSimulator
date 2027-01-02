//! Every program in a container finds the certificate authority of the local
//! services in an environment variable, except a browser. Chromium on Linux
//! trusts its own roots and those in the NSS database in the home directory of
//! the user. This writes such a database, as `certutil -A -t "C,,"` does.
//! https://chromium.googlesource.com/chromium/src/+/main/docs/linux/cert_management.md
use crate::failure::Result;
use md5::Md5;
use openssl::x509::X509;
use rusqlite::{Connection, params_from_iter};
use sha1::{Digest as _, Sha1};

// The columns are PKCS #11 attributes, by their number in hexadecimal.
const LAYOUT: &str = "CREATE TABLE nssPublic (id PRIMARY KEY UNIQUE ON CONFLICT ABORT, a0, a1, a2, a3, a10, a11, a12, a80, a81, a82, a83, a84, a85, a86, a87, a88, a89, a8a, a8b, a90,
 a100, a101, a102, a103, a104, a105, a106, a107, a108, a109, a10a, a10b, a10c, a110, a111, a120, a121, a122, a123, a124, a125, a126, a127, a128, a129, a130, a131, a132, a133, a134,
 a160, a161, a162, a163, a164, a165, a166, a170, a180, a181, a200, a201, a202, a210, a300, a301, a302, a400, a401, a402, a403, a404, a405, a406, a480, a481, a482, a500, a501, a502, a503,
 a40000211, a40000212, a80000001, ace534351, ace534352, ace534353, ace534354, ace534355, ace534356, ace534357, ace534358, ace534364, ace534365, ace534366, ace534367, ace534368, ace534369,
 ace534373, ace534374, ace536351, ace536352, ace536353, ace536354, ace536355, ace536356, ace536357, ace536358, ace536359, ace53635a, ace53635b, ace53635c, ace53635d, ace53635e, ace53635f,
 ace536360, ace5363b4, ace5363b5, ad5a0db00);
CREATE INDEX issuer ON nssPublic (a81);
CREATE INDEX subject ON nssPublic (a101);
CREATE INDEX label ON nssPublic (a3);
CREATE INDEX ckaid ON nssPublic (a102);";

const CERTIFICATE: u32 = 1; // CKO_CERTIFICATE
const TRUST: u32 = 0xce53_4353; // CKO_NSS_TRUST
const TRUSTED_CA: u32 = 0xce53_4352; // CKT_NSS_TRUSTED_DELEGATOR, for servers
const UNDECIDED: u32 = 0xce53_4353; // CKT_NSS_MUST_VERIFY_TRUST, for every other use

/// One element of a DER structure, and what follows it.
struct Element<'a> {
    tag: u8,
    /// The element with its tag and its length.
    whole: &'a [u8],
    content: &'a [u8],
    rest: &'a [u8],
}

fn element(der: &[u8]) -> Option<Element<'_>> {
    let (&tag, after) = der.split_first()?;
    let (&first, mut after) = after.split_first()?;
    let mut length = usize::from(first);
    if first & 0x80 != 0 {
        let size = usize::from(first & 0x7f);
        if size > 4 || size > after.len() {
            return None;
        }
        length = after[..size]
            .iter()
            .fold(0, |n, byte| n << 8 | usize::from(*byte));
        after = &after[size..];
    }
    let (content, rest) = (after.get(..length)?, after.get(length..)?);
    Some(Element {
        tag,
        whole: &der[..der.len() - rest.len()],
        content,
        rest,
    })
}

/// The parts of a certificate authority as its certificate holds them.
struct Authority<'a> {
    serial: &'a [u8],
    issuer: &'a [u8],
    subject: &'a [u8],
    key: &'a [u8],
}

impl<'a> Authority<'a> {
    /// Nothing for the certificate of a server, which is no authority.
    fn read(der: &'a [u8]) -> Option<Self> {
        let mut rest = element(element(der)?.content)?.content;
        let mut next = || -> Option<Element<'a>> {
            let part = element(rest)?;
            rest = part.rest;
            Some(part)
        };
        let mut serial = next()?;
        if serial.tag == 0xa0 {
            serial = next()?; // after the version
        }
        next()?; // the algorithm of the signature
        let issuer = next()?.whole;
        next()?; // the validity
        let (subject, key) = (next()?.whole, next()?.whole);
        let mut extensions = loop {
            let part = next()?;
            if part.tag == 0xa3 {
                break element(part.content)?.content;
            }
        };
        while let Some(extension) = element(extensions) {
            extensions = extension.rest;
            let name = element(extension.content)?;
            // basicConstraints is a sequence that begins with cA TRUE.
            if name.content == [0x55, 0x1d, 0x13] {
                let mut value = element(name.rest)?;
                if value.tag == 1 {
                    value = element(value.rest)?; // after the flag "critical"
                }
                let constraints = element(value.content)?;
                let flag = element(constraints.content)?;
                return (flag.tag == 1 && flag.content != [0]).then_some(Self {
                    serial: serial.whole,
                    issuer,
                    subject,
                    key,
                });
            }
        }
        None
    }
}

/// A database that trusts the certificate authorities in `ca` for servers and
/// for nothing else.
pub fn trust(ca: &str) -> Result<Vec<u8>> {
    let failed = |e: &dyn std::fmt::Display| e.to_string();
    let mut db = Connection::open_in_memory().map_err(|e| failed(&e))?;
    db.execute_batch(LAYOUT).map_err(|e| failed(&e))?;
    let (yes, no, none) = (vec![1], vec![0], vec![0xa5, 0, 0x5a]); // The last one is an empty value.
    let number = |value: u32| value.to_be_bytes().to_vec();
    let mut id = 0;
    let mut add = |attributes: &[(&str, Vec<u8>)]| {
        id += 1;
        let (mut columns, mut marks) = (String::from("id"), id.to_string());
        for (name, _) in attributes {
            columns += &format!(", {name}");
            marks += ", ?";
        }
        db.execute(
            &format!("INSERT INTO nssPublic ({columns}) VALUES ({marks})"),
            params_from_iter(attributes.iter().map(|(_, value)| value)),
        )
        .map_err(|e| failed(&e))
    };
    for certificate in X509::stack_from_pem(ca.as_bytes()).map_err(|e| failed(&e))? {
        let der = certificate.to_der().map_err(|e| failed(&e))?;
        let Some(authority) = Authority::read(&der) else {
            continue;
        };
        let label = certificate
            .subject_name()
            .entries_by_nid(openssl::nid::Nid::COMMONNAME)
            .last()
            .map(|name| name.data().as_slice().to_vec())
            .unwrap_or_default();
        add(&[
            ("a0", number(CERTIFICATE)),
            ("a1", yes.clone()),
            ("a2", no.clone()),
            ("a3", label),
            ("a11", der.clone()),
            ("a80", number(0)),
            ("a81", authority.issuer.to_vec()),
            ("a82", authority.serial.to_vec()),
            ("a101", authority.subject.to_vec()),
            ("a102", Sha1::digest(authority.key).to_vec()),
            ("a170", yes.clone()),
        ])?;
        add(&[
            ("a0", number(TRUST)),
            ("a1", yes.clone()),
            ("a2", no.clone()),
            ("a3", none.clone()),
            ("a81", authority.issuer.to_vec()),
            ("a82", authority.serial.to_vec()),
            ("a170", yes.clone()),
            ("ace536358", number(TRUSTED_CA)),
            ("ace536359", number(UNDECIDED)),
            ("ace53635a", number(UNDECIDED)),
            ("ace53635b", number(UNDECIDED)),
            ("ace536360", no.clone()),
            ("ace5363b4", Sha1::digest(&der).to_vec()),
            ("ace5363b5", Md5::digest(&der).to_vec()),
        ])?;
    }
    Ok(db.serialize("main").map_err(|e| failed(&e))?.to_vec())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_authorities_are_trusted() {
        let now = 1_800_000_000_000_000_000;
        let (authority, _) = crate::certificate::create(&["tides.test".into()], now).unwrap();
        let mut db = Connection::open_in_memory().unwrap();
        let data = trust(&authority).unwrap();
        db.deserialize_read_exact("main", &*data, data.len(), true)
            .unwrap();
        let der = X509::from_pem(authority.as_bytes())
            .unwrap()
            .to_der()
            .unwrap();
        let rows: Vec<(Vec<u8>, Vec<u8>)> = db
            .prepare("SELECT a0, coalesce(a11, ace5363b4) FROM nssPublic ORDER BY id")
            .unwrap()
            .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
            .unwrap()
            .collect::<Result<_, _>>()
            .unwrap();
        assert_eq!(
            rows,
            [
                (CERTIFICATE.to_be_bytes().into(), der.clone()),
                (TRUST.to_be_bytes().into(), Sha1::digest(&der).to_vec()),
            ]
        );
        assert!(trust("-----BEGIN CERTIFICATE-----\nMAA=\n-----END CERTIFICATE-----\n").is_err());
    }
}
