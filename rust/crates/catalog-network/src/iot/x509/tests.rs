use super::*;
use openssl::{
    ec::EcKey,
    pkey::{PKeyRef, Private},
};

const START: i64 = 1_700_000_000;

fn built(key: &PKeyRef<Private>, hash: MessageDigest, more: bool) -> Vec<u8> {
    let mut builder = X509::builder().unwrap();
    builder.set_version(2).unwrap();
    builder.set_pubkey(key).unwrap();
    let from = Asn1Time::from_unix(START).unwrap();
    let until = Asn1Time::from_str_x509("20600102030405Z").unwrap();
    builder.set_not_before(&from).unwrap();
    builder.set_not_after(&until).unwrap();
    for _ in 0..=usize::from(more) {
        let usage = ExtendedKeyUsage::new().client_auth().build().unwrap();
        builder.append_extension(usage).unwrap();
    }
    builder.sign(key, hash).unwrap();
    builder.build().to_der().unwrap()
}

fn curve(name: Nid) -> PKey<Private> {
    let group = EcGroup::from_curve_name(name).unwrap();
    PKey::from_ec_key(EcKey::generate(&group).unwrap()).unwrap()
}

fn refusal(der: &[u8]) -> &'static str {
    accept(&text(der)).err().unwrap_or("accepted")
}

#[test]
fn keys_and_signatures_that_the_service_documents() {
    let sha256 = MessageDigest::sha256();
    for (name, taken) in [
        (Nid::X9_62_PRIME256V1, "accepted"),
        (Nid::SECP384R1, "accepted"),
        (Nid::SECP521R1, "accepted"),
        (
            Nid::SECP224R1,
            "ECC certificate keys must use NIST P-256, P-384 or P-521.",
        ),
        (
            Nid::SECP256K1,
            "The certificate is not a valid X.509 certificate.",
        ),
    ] {
        assert_eq!(refusal(&built(&curve(name), sha256, false)), taken);
    }
    let ec = curve(Nid::X9_62_PRIME256V1);
    assert_eq!(
        refusal(&built(&ec, MessageDigest::sha1(), false)),
        "The certificate signature algorithm is not supported by AWS IoT."
    );
    assert_eq!(
        refusal(&built(&ec, sha256, true)),
        "The certificate is not a valid X.509 certificate."
    );
    let small = PKey::from_rsa(Rsa::generate(1024).unwrap()).unwrap();
    assert_eq!(
        refusal(&built(&small, sha256, false)),
        "RSA certificate keys must have at least 2048 bits."
    );
    let edwards = PKey::generate_ed25519().unwrap();
    assert!(
        refusal(&built(&edwards, MessageDigest::null(), false)).starts_with("Certificate keys")
    );
}

#[test]
fn one_whole_block_with_its_times() {
    let key = curve(Nid::X9_62_PRIME256V1);
    let der = built(&key, MessageDigest::sha256(), false);
    let pem = text(&der);
    let accepted = accept(&format!("\n {pem}\n\t")).ok().unwrap();
    assert_eq!(accepted.der, der);
    assert_eq!(accepted.not_before.unix_timestamp(), START);
    assert_eq!(accepted.not_after.unix_timestamp(), 2_840_238_245);
    for (bad, reason) in [
        (format!("{pem}{pem}"), "one PEM"),
        (format!("x{pem}"), "one PEM"),
        (pem.replace("-----\n", "-----\nA: b\n"), "one PEM"),
        (pem.replace("CERTIFICATE", "PUBLIC KEY"), "one PEM"),
        (format!("{pem}\u{1}"), "control character"),
        (text(&[&der[..], &[0]].concat()), "not a valid"),
        (text(&der[..der.len() - 1]), "not a valid"),
        (text(&[]), "not a valid"),
    ] {
        let refused = accept(&bad).err().unwrap_or("accepted");
        assert!(refused.contains(reason), "{refused} for {bad}");
    }
}

#[test]
fn a_probabilistic_signature_needs_matching_hashes_and_salt() {
    let parameters = |hash: u8, mask: u8, salt: u8, rest: &[u8]| {
        let named = |n: u8| [&[0x30, 13, 6, 9][..], SHA2, &[n, 5, 0]].concat();
        let hash = [&[0xa0, 15][..], &named(hash)].concat();
        let mask = [&[0xa1, 28, 0x30, 26, 6, 9][..], MGF1, &named(mask)].concat();
        let all = [&hash[..], &mask, &[0xa2, 3, 2, 1, salt], rest].concat();
        [&[0x30, all.len() as u8][..], &all].concat()
    };
    assert!(pss(&parameters(1, 1, 32, &[])).is_some());
    assert!(pss(&parameters(3, 3, 64, &[0xa3, 3, 2, 1, 1])).is_some());
    assert!(pss(&parameters(3, 3, 64, &[0xa3, 3, 2, 1, 2])).is_none());
    assert!(pss(&parameters(1, 2, 32, &[])).is_none());
    assert!(pss(&parameters(1, 1, 20, &[])).is_none());
    assert!(pss(&[]).is_none());
}

#[test]
fn an_issued_certificate_registers_and_keeps_its_key() {
    let now = OffsetDateTime::from_unix_timestamp(START).unwrap();
    let issued = issue([0x7f; 16], now, "20491231235959Z").unwrap();
    let accepted = accept(&text(&issued.der)).ok().unwrap();
    assert_eq!(accepted.not_before, now);
    assert_eq!(accepted.not_after.unix_timestamp(), 2_524_607_999);
    let private = Rsa::private_key_from_pem(issued.private.as_bytes()).unwrap();
    let public = PKey::from_rsa(private).unwrap();
    let public = pem::encode("PUBLIC KEY", &public.public_key_to_der().unwrap());
    assert_eq!(public, issued.public);
}

#[test]
fn names_of_hosts_and_mailboxes() {
    use names::{domain, mailbox, uri};
    for sound in [
        "http://a.b:80/c%20d",
        "x://a:b:80",
        "http://[fe80::1%25en0]:1",
        "http://u@v@h",
        "urn:x:y%zz",
        "//h/p",
        "http://h%25x",
    ] {
        assert!(uri(sound), "{sound}");
    }
    for bad in [
        "http://a:b:80",
        "http://a..b",
        "http://h%41",
        "http://[1.2.3.4]",
        "http://[fe80::1%25]",
        "1a:b",
        "http://h#%zz",
    ] {
        assert!(!uri(bad), "{bad}");
    }
    assert!(domain(b".a", true) && !domain(b".a", false) && !domain(b"a.", true));
    assert!(mailbox(br#""a b"@c"#) && mailbox(br"a\@b@c") && mailbox(b"a@"));
    assert!(!mailbox(b"a..b@c") && !mailbox(b"a b@c") && !mailbox(b"a@.b"));
}
