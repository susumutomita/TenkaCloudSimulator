//! Checksums of downloads: CRC64 as Azure Storage uses it, and the structured
//! message XSM 1.0 that carries it.
use crate::storage::Result;
use tenka_sim_rules::azure::blob::{MAX_CHECKED, STRUCTURED_SIZE};

const TABLE: [u64; 256] = {
    let mut table = [0; 256];
    let mut i = 0;
    while i < 256 {
        let mut crc = i as u64;
        let mut bit = 0;
        while bit < 8 {
            crc = (crc >> 1)
                ^ if crc & 1 == 1 {
                    0x9a6c_9329_ac4b_c9b5
                } else {
                    0
                };
            bit += 1;
        }
        table[i] = crc;
        i += 1;
    }
    table
};

pub(super) fn crc64(bytes: &[u8]) -> [u8; 8] {
    let crc = bytes.iter().fold(!0u64, |crc, byte| {
        (crc >> 8) ^ TABLE[usize::from(crc as u8 ^ byte)]
    });
    (!crc).to_le_bytes()
}

/// A message of one segment. The segment and the message have the same bytes,
/// and so the same checksum.
pub(super) fn message(data: &[u8]) -> Result<Vec<u8>> {
    if data.len() > MAX_CHECKED {
        return Err(STRUCTURED_SIZE.into());
    }
    let size = data.len() + 39;
    let mut wire = Vec::with_capacity(size);
    wire.push(1);
    wire.extend((size as u64).to_le_bytes());
    // Checksums of 64 bits, one segment, and this is segment one.
    wire.extend([1, 0, 1, 0, 1, 0]);
    wire.extend((data.len() as u64).to_le_bytes());
    wire.extend(data);
    let sum = crc64(data);
    wire.extend(sum);
    wire.extend(sum);
    Ok(wire)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn the_message_frames_the_bytes() {
        // The check value of CRC-64/NVME.
        assert_eq!(crc64(b"123456789"), 0xae8b_1486_0a79_9888u64.to_le_bytes());
        let wire = message(b"abc").unwrap();
        assert_eq!(wire.len(), 42);
        assert_eq!(&wire[23..26], b"abc");
        assert_eq!(wire[26..34], wire[34..42]);
        assert!(message(&vec![0; MAX_CHECKED + 1]).is_err());
    }
}
