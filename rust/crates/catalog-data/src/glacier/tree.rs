//! The SHA-256 tree hash of Amazon S3 Glacier.
use super::MIB;
use sha2::{Digest, Sha256};
use std::fmt::Write;

fn hex(digest: &[u8]) -> String {
    digest.iter().fold(String::new(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

pub(super) fn linear(data: &[u8]) -> String {
    hex(&Sha256::digest(data))
}

/// The digests of 1 MiB chunks are hashed in adjacent pairs, level by level.
/// A digest without a partner moves up unchanged.
pub(super) fn hash(data: &[u8]) -> String {
    let mut level: Vec<Vec<u8>> = data
        .chunks(MIB as usize)
        .map(|chunk| Sha256::digest(chunk).to_vec())
        .collect();
    while level.len() > 1 {
        level = level
            .chunks(2)
            .map(|pair| match pair {
                [one] => one.clone(),
                _ => Sha256::digest(pair.concat()).to_vec(),
            })
            .collect();
    }
    level
        .first()
        .map_or_else(|| linear(data), |digest| hex(digest))
}

/// Whether `[start, end]` of `total` bytes starts on a 1 MiB boundary and ends
/// just before one or at the last byte.
pub(super) fn megabyte_aligned(start: i64, end: i64, total: i64) -> bool {
    start % MIB == 0 && ((end + 1) % MIB == 0 || end + 1 == total)
}

/// Whether the tree hash of `[start, end]` is a node of the tree of all the
/// bytes: 2^n chunks from a multiple of 2^n, cut short only by the end.
pub(super) fn aligned(start: i64, end: i64, total: i64) -> bool {
    if !megabyte_aligned(start, end, total) {
        return false;
    }
    let (first, last) = (start / MIB, (end + MIB) / MIB);
    let chunks = (total + MIB - 1) / MIB;
    let mut span = 1;
    while first % span == 0 {
        if last == chunks.min(first + span) {
            return true;
        }
        if first + span >= chunks {
            break;
        }
        span *= 2;
    }
    false
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hashes_follow_the_documented_tree() {
        let mib = MIB as usize;
        let data: Vec<u8> = (0..3 * mib).map(|i| (i % 251) as u8).collect();
        let leaf = |i: usize| Sha256::digest(&data[i * mib..(i + 1) * mib]).to_vec();
        assert_eq!(hash(b""), linear(b""));
        assert_eq!(hash(&data[..mib]), hex(&leaf(0)));
        let pair = Sha256::digest([leaf(0), leaf(1)].concat()).to_vec();
        assert_eq!(hash(&data[..2 * mib]), hex(&pair));
        let root = Sha256::digest([pair, leaf(2)].concat());
        assert_eq!(hash(&data), hex(&root));
    }

    #[test]
    fn only_nodes_of_the_tree_are_aligned() {
        let total = 5 * MIB + 7;
        let range = |first: i64, last: i64| aligned(first * MIB, last * MIB - 1, total);
        assert!(range(0, 1) && range(0, 2) && range(0, 4) && range(2, 4) && range(4, 5));
        assert!(!range(1, 3) && !range(0, 3) && !range(2, 5));
        assert!(aligned(0, total - 1, total) && aligned(4 * MIB, total - 1, total));
        assert!(!aligned(1, MIB - 1, total) && !aligned(0, MIB, total));
    }
}
