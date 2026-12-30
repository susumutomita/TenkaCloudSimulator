//! Part and completion contracts. The adapter computes digests over bytes.
use super::{Failure, Result};
use crate::buckets::attributes::Algorithm;
use alloc::{
    format,
    string::{String, ToString},
};

pub const FULL: &str = "FULL_OBJECT";
pub const COMPOSITE: &str = "COMPOSITE";
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Plan {
    pub algorithm: Algorithm,
    pub composite: bool,
}
impl Plan {
    pub fn kind(self) -> &'static str {
        if self.composite { COMPOSITE } else { FULL }
    }
    pub fn parse(name: &str, kind: &str) -> Result<Option<Self>> {
        if !matches!(kind, "" | FULL | COMPOSITE) {
            return Err(Failure::new(
                "InvalidRequest",
                "Value for x-amz-checksum-type header is invalid.",
            ));
        }
        if name.is_empty() {
            if !kind.is_empty() {
                return Err(Failure::new(
                    "InvalidRequest",
                    "The x-amz-checksum-type header can only be used with the x-amz-checksum-algorithm header.",
                ));
            }
            return Ok(None);
        }
        let algorithm = Algorithm::ALL
            .into_iter()
            .find(|a| a.name() == name)
            .ok_or_else(|| {
                Failure::unsupported(
                    "Unsupported checksum algorithm: use CRC32, CRC32C, CRC64NVME, SHA1 or SHA256.",
                )
            })?;
        let composite = kind == COMPOSITE || kind.is_empty() && algorithm != Algorithm::Crc64Nvme;
        let plan = Self {
            algorithm,
            composite,
        };
        if algorithm == Algorithm::Crc64Nvme && composite
            || matches!(algorithm, Algorithm::Sha1 | Algorithm::Sha256) && !composite
        {
            return Err(Failure::new(
                "InvalidRequest",
                format!(
                    "The {} checksum type cannot be used with the {} checksum algorithm.",
                    plan.kind(),
                    name.to_ascii_lowercase()
                ),
            ));
        }
        Ok(Some(plan))
    }
    fn mismatch(self, actual: Option<Algorithm>) -> Failure {
        let expected = self.algorithm.name().to_ascii_lowercase();
        let actual = actual.map_or("null", Algorithm::name).to_ascii_lowercase();
        Failure::new(
            "InvalidRequest",
            format!(
                "Checksum Type mismatch occurred, expected checksum Type: {expected}, actual checksum Type: {actual}"
            ),
        )
    }
    pub fn part(self, sent: Option<Algorithm>) -> Result<Algorithm> {
        if sent != Some(self.algorithm) && (sent.is_some() || self.composite) {
            return Err(self.mismatch(sent));
        }
        Ok(self.algorithm)
    }
    pub fn completion(
        upload: Option<Self>,
        sent: Option<Algorithm>,
        kind: &str,
    ) -> Result<Option<Self>> {
        // For an undeclared upload, S3 only saves a CRC64NVME sent at completion.
        let plan = upload.or_else(|| {
            sent.filter(|a| *a == Algorithm::Crc64Nvme)
                .map(|algorithm| Self {
                    algorithm,
                    composite: false,
                })
        });
        if !kind.is_empty() && kind != plan.map_or(FULL, Self::kind) {
            return Err(Failure::new(
                "BadDigest",
                "The x-amz-checksum-type does not match the checksum type of the multipart upload.",
            ));
        }
        if let Some(p) = plan
            && sent.is_some_and(|a| a != p.algorithm)
        {
            return Err(p.mismatch(sent));
        }
        Ok(plan)
    }
    pub fn member(self, index: usize, number: i64, present: bool) -> Result<()> {
        if !self.composite {
            return Ok(());
        }
        if !present {
            return Err(Failure::new(
                "InvalidRequest",
                format!(
                    "The upload was created using a {} checksum. The complete request must include the checksum for each part. It was missing for part {number} in the request.",
                    self.algorithm.name().to_ascii_lowercase()
                ),
            ));
        }
        if index as i64 + 1 != number {
            return Err(Failure::new(
                "InvalidPartOrder",
                "Parts of an upload with a composite checksum must use consecutive part numbers that begin with 1.",
            ));
        }
        Ok(())
    }
    pub fn completed(self, actual: String, sent: &str, parts: usize) -> Result<String> {
        let saved = if self.composite {
            format!("{actual}-{parts}")
        } else {
            actual.clone()
        };
        if !sent.is_empty() && sent != actual && sent != saved {
            return Err(Failure::new(
                "BadDigest",
                format!(
                    "The {} you specified did not match the calculated checksum.",
                    self.algorithm.name().to_ascii_lowercase()
                ),
            ));
        }
        Ok(saved)
    }
}
pub fn size(sent: &str, actual: usize) -> Result<()> {
    if !sent.is_empty() && sent != actual.to_string() {
        return Err(Failure::new(
            "InvalidRequest",
            "The provided x-amz-mp-object-size does not match the size of the completed object.",
        ));
    }
    Ok(())
}
