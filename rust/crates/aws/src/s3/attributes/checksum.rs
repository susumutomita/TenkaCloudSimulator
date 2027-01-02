//! Full-object digests. S3 sends the standard base64 of the big-endian bytes.
use base64::{Engine, engine::general_purpose::STANDARD};
use http::HeaderMap;
use md5::{Digest as _, Md5};
use sha1::Sha1;
use sha2::{Digest as _, Sha256};
use tenka_sim_rules::buckets::{
    Failure,
    attributes::{self as rules, Algorithm},
};

const fn table(polynomial: u64) -> [u64; 256] {
    let mut entries = [0; 256];
    let mut n = 0;
    while n < entries.len() {
        let mut crc = n as u64;
        let mut bit = 0;
        while bit < 8 {
            crc = (crc >> 1) ^ if crc & 1 == 1 { polynomial } else { 0 };
            bit += 1;
        }
        entries[n] = crc;
        n += 1;
    }
    entries
}

fn crc(data: &[u8], table: &[u64; 256], mask: u64) -> u64 {
    let mut value = mask;
    for &byte in data {
        value = table[((value as u8) ^ byte) as usize] ^ (value >> 8);
    }
    value ^ mask
}

pub(super) fn digest(algorithm: Algorithm, data: &[u8]) -> String {
    const CASTAGNOLI: [u64; 256] = table(0x82f63b78);
    const NVME: [u64; 256] = table(0x9a6c9329ac4bc9b5);
    match algorithm {
        Algorithm::Crc32 => STANDARD.encode(crc32fast::hash(data).to_be_bytes()),
        Algorithm::Crc32c => {
            STANDARD.encode((crc(data, &CASTAGNOLI, u32::MAX as u64) as u32).to_be_bytes())
        }
        Algorithm::Crc64Nvme => STANDARD.encode(crc(data, &NVME, u64::MAX).to_be_bytes()),
        Algorithm::Sha1 => STANDARD.encode(Sha1::digest(data)),
        Algorithm::Sha256 => STANDARD.encode(Sha256::digest(data)),
    }
}

/// Bucket configuration operations accept multiple independent checksums.
pub(super) fn checksums(h: &HeaderMap, data: &[u8]) -> Result<(), Failure> {
    let md5 = super::super::value(h, "content-md5");
    if !md5.is_empty() {
        rules::verify("Content-MD5", md5, &STANDARD.encode(Md5::digest(data)))?;
    }
    for a in Algorithm::ALL {
        let sent = super::super::value(h, a.header());
        if !sent.is_empty() {
            rules::verify(a.header(), sent, &digest(a, data))?;
        }
    }
    Ok(())
}
