//! The hashes of the standard library, with and without a key.
use sha2::Digest;

#[derive(Clone, Copy)]
pub enum Hash {
    Md5,
    Sha1,
    Sha224,
    Sha256,
    Sha384,
    Sha512,
}

impl Hash {
    pub fn find(name: &str) -> Option<Self> {
        Some(match name {
            "MD5" => Self::Md5,
            "SHA1" => Self::Sha1,
            "SHA224" => Self::Sha224,
            "SHA256" => Self::Sha256,
            "SHA384" => Self::Sha384,
            "SHA512" => Self::Sha512,
            _ => return None,
        })
    }
    fn block(self) -> usize {
        match self {
            Self::Sha384 | Self::Sha512 => 128,
            _ => 64,
        }
    }
}

pub fn sum(hash: Hash, data: &[u8]) -> Vec<u8> {
    use md5::Digest as _;
    match hash {
        Hash::Md5 => md5::Md5::digest(data).to_vec(),
        Hash::Sha1 => sha1::Sha1::digest(data).to_vec(),
        Hash::Sha224 => sha2::Sha224::digest(data).to_vec(),
        Hash::Sha256 => sha2::Sha256::digest(data).to_vec(),
        Hash::Sha384 => sha2::Sha384::digest(data).to_vec(),
        Hash::Sha512 => sha2::Sha512::digest(data).to_vec(),
    }
}

/// HMAC of RFC 2104. The crate for it takes the hashes of one version of
/// another crate, and these are of two.
pub fn keyed(hash: Hash, key: &[u8], data: &[u8]) -> Vec<u8> {
    let mut block = if key.len() > hash.block() {
        sum(hash, key)
    } else {
        key.to_vec()
    };
    block.resize(hash.block(), 0);
    let pad = |with: u8, data: &[u8]| {
        let mut all: Vec<u8> = block.iter().map(|b| b ^ with).collect();
        all.extend(data);
        sum(hash, &all)
    };
    pad(0x5C, &pad(0x36, data))
}
