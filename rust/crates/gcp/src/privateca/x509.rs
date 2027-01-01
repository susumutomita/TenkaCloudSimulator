//! X.509 as crypto/x509 of Go reads and writes it, as far as an authority needs
//! it. The library behind the keys has its own certificates, but it takes other
//! ones and hides the parts that the API shows.
mod certificate;
mod der;
mod key;
mod pem;
mod template;
mod text;
mod trust;

pub(super) use certificate::{
    Certificate, Extended, Request, decode_certificate, description, encode_chain, parse_all,
    parse_request,
};
pub(super) use key::{IssuerKey, Public, check_key, public_key};
pub(super) use template::{
    List, Revoked, Template, check_urls, encode, is_empty_name, new_serial, request,
};
pub(super) use trust::{issued_by, verify};

/// A result whose refusal is the text of an error of Go, without a period.
type Text<T> = Result<T, String>;

pub(super) fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}
pub(super) fn unhex(text: &str) -> Option<Vec<u8>> {
    let digits = text.as_bytes().chunks(2);
    let byte = |pair: &[u8]| u8::from_str_radix(std::str::from_utf8(pair).ok()?, 16).ok();
    digits.map(byte).collect()
}
