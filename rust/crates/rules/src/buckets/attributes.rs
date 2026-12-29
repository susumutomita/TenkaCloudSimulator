//! Admission for metadata and checksums on a single S3 object.
use super::Failure;
use alloc::format;

pub const USER: &str = "x-amz-meta-";
pub const SYSTEM: [&str; 5] = [
    "Cache-Control",
    "Content-Disposition",
    "Content-Encoding",
    "Content-Language",
    "Expires",
];

pub fn metadata_size(system: usize, user: usize) -> Result<(), Failure> {
    if system > 2048 || user > 2048 {
        return Err(Failure::new(
            "MetadataTooLarge",
            "Your metadata headers exceed the maximum allowed metadata size of 2048 bytes.",
        ));
    }
    Ok(())
}

pub fn user_value_allowed(value: &str) -> bool {
    !value.bytes().any(|b| (b < b' ' && b != b'\t') || b == 0x7f)
}

pub fn checksum_mode(mode: &[u8]) -> Result<bool, Failure> {
    if !mode.is_empty() && !mode.eq_ignore_ascii_case(b"ENABLED") {
        return Err(Failure::new(
            "InvalidArgument",
            "x-amz-checksum-mode must be ENABLED.",
        ));
    }
    Ok(!mode.is_empty())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Algorithm {
    Crc32,
    Crc32c,
    Crc64Nvme,
    Sha1,
    Sha256,
}
impl Algorithm {
    pub const ALL: [Self; 5] = [
        Self::Crc32,
        Self::Crc32c,
        Self::Crc64Nvme,
        Self::Sha1,
        Self::Sha256,
    ];

    pub fn name(self) -> &'static str {
        match self {
            Self::Crc32 => "CRC32",
            Self::Crc32c => "CRC32C",
            Self::Crc64Nvme => "CRC64NVME",
            Self::Sha1 => "SHA1",
            Self::Sha256 => "SHA256",
        }
    }

    pub fn header(self) -> &'static str {
        match self {
            Self::Crc32 => "x-amz-checksum-crc32",
            Self::Crc32c => "x-amz-checksum-crc32c",
            Self::Crc64Nvme => "x-amz-checksum-crc64nvme",
            Self::Sha1 => "x-amz-checksum-sha1",
            Self::Sha256 => "x-amz-checksum-sha256",
        }
    }
}

/// Reject conflicting declarations before checking Content-MD5 or any body digest.
pub fn declared<'a>(header: impl Fn(&str) -> &'a [u8]) -> Result<Option<Algorithm>, Failure> {
    let mut sent = Algorithm::ALL
        .into_iter()
        .filter(|a| !header(a.header()).is_empty());
    let selected = sent.next();
    if sent.next().is_some() {
        return Err(Failure::new(
            "InvalidRequest",
            "Expecting a single x-amz-checksum- header. Multiple checksum Types are not allowed.",
        ));
    }
    let named = header("x-amz-sdk-checksum-algorithm");
    if !named.is_empty() {
        if !Algorithm::ALL.iter().any(|a| a.name().as_bytes() == named) {
            return Err(Failure::unsupported(
                "Unsupported checksum algorithm: use CRC32, CRC32C, CRC64NVME, SHA1 or SHA256.",
            ));
        }
        let Some(algorithm) = selected else {
            return Err(Failure::new(
                "InvalidRequest",
                "x-amz-sdk-checksum-algorithm specified, but no corresponding x-amz-checksum-* header was found.",
            ));
        };
        if algorithm.name().as_bytes() != named {
            return Err(Failure::new(
                "BadDigest",
                "The x-amz-sdk-checksum-algorithm and the x-amz-checksum- header name different algorithms.",
            ));
        }
    }
    Ok(selected)
}

pub fn verify(name: &str, sent: &[u8], actual: &str) -> Result<(), Failure> {
    if sent != actual.as_bytes() {
        return Err(Failure::new(
            "BadDigest",
            format!("The {name} checksum does not match the object body."),
        ));
    }
    Ok(())
}

pub struct Read {
    pub checksum: bool,
    pub user: bool,
    pub system: bool,
}

pub fn read(checksum: bool, signed: bool, status: u16) -> Read {
    Read {
        checksum: checksum && status == 200,
        user: matches!(status, 200 | 206),
        system: signed && matches!(status, 200 | 206 | 304),
    }
}
