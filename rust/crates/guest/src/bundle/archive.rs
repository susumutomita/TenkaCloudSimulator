//! Stream both digests. Use tar headers only, never an unpack operation.
//! In particular, an extended header must not silently rewrite the next path.
use super::{storage::Root, *};
use anyhow::bail;
use flate2::read::MultiGzDecoder;
use sha2::{Digest, Sha256};
use std::io::Write;
use tar::{EntryType, Header};

struct Compressed<'a, R> {
    archive: io::Take<R>,
    cancelled: &'a dyn Fn() -> bool,
    digest: Sha256,
}

impl<R: Read> Read for Compressed<'_, R> {
    fn read(&mut self, out: &mut [u8]) -> io::Result<usize> {
        check(self.cancelled)?;
        let n = self.archive.read(out)?;
        self.digest.update(&out[..n]);
        Ok(n)
    }
}

const BLOCK: usize = 512;

fn block(reader: &mut impl Read) -> Result<Option<[u8; BLOCK]>> {
    let mut bytes = [0; BLOCK];
    if reader.read(&mut bytes[..1])? == 0 {
        return Ok(None);
    }
    reader.read_exact(&mut bytes[1..])?;
    Ok(Some(bytes))
}

fn pad(reader: &mut impl Read, size: u64) -> Result<()> {
    let n = (BLOCK - size as usize % BLOCK) % BLOCK;
    Ok(reader.read_exact(&mut [0; BLOCK][..n])?)
}

// archive/tar validates the numeric fields even though permissions, owner
// and times are never applied to the extracted assets. Decode into i128 so a
// 12-byte binary size cannot silently wrap before checking Go's int64 limit.
fn number(field: &[u8]) -> Result<i64> {
    if field[0] & 0x80 != 0 {
        let mut value = i128::from(field[0] & 0x7f);
        if field[0] & 0x40 != 0 {
            value -= 128;
        }
        for b in &field[1..] {
            value = (value << 8) | i128::from(*b);
        }
        return Ok(value.try_into()?);
    }
    let digits = std::str::from_utf8(field)?.trim_matches([' ', '\0']);
    let digits = digits.split('\0').next().unwrap_or_default();
    if digits.is_empty() {
        return Ok(0);
    }
    ensure!(
        digits.bytes().all(|d| matches!(d, b'0'..=b'7')),
        "invalid tar numeric field"
    );
    Ok(i64::from_str_radix(digits, 8)?)
}

// tar uses eight spaces in place of the stored checksum. Like archive/tar,
// recognize both the POSIX unsigned sum and the historical signed sum.
fn header(bytes: &[u8; BLOCK]) -> Result<&Header> {
    let h = Header::from_byte_slice(bytes);
    let checksum = h.cksum()?;
    let v7 = h.as_old();
    number(&v7.mode)?;
    number(&v7.uid)?;
    number(&v7.gid)?;
    number(&v7.mtime)?;
    if h.as_ustar().is_some() || h.as_gnu().is_some() {
        number(&bytes[329..337])?;
        number(&bytes[337..345])?;
    }
    let mut sum = 8 * i32::from(b' ');
    let mut signed = sum;
    for &v in bytes[..148].iter().chain(&bytes[156..]) {
        sum += i32::from(v);
        signed += i32::from(v as i8);
    }
    ensure!(
        i64::from(checksum) == i64::from(sum) || i64::from(checksum) == i64::from(signed),
        "invalid tar header checksum"
    );
    Ok(h)
}

const UNEXPECTED: &str = "unexpected guest bundle archive entry";
const TRAILING: &str = "trailing or corrupt guest bundle data";
const INTEGRITY: &str = "guest bundle archive integrity mismatch";

fn unpack(
    reader: &mut impl Read,
    root: Root,
    bundle: &Bundle,
    cancelled: &dyn Fn() -> bool,
) -> Result<()> {
    let mut remaining = bundle
        .files
        .iter()
        .map(|(k, v)| (k.as_str(), v))
        .collect::<BTreeMap<_, _>>();
    let mut buffer = vec![0; 64 << 10];
    let mut long_name = None;
    while let Some(bytes) = block(reader)? {
        check(cancelled)?;
        if bytes == [0; BLOCK] {
            // Go accepts clean EOF or one or two terminal zero records.
            if let Some(second) = block(reader)? {
                ensure!(second == [0; BLOCK], TRAILING);
                ensure!(matches!(reader.read(&mut [0]), Ok(0)), TRAILING);
            }
            break;
        }
        let h = header(&bytes)?;
        let size = u64::try_from(number(&h.as_old().size)?)?;
        if matches!(
            h.entry_type(),
            EntryType::GNULongName | EntryType::GNULongLink
        ) {
            ensure!(size <= 1 << 20, UNEXPECTED);
            let mut name = vec![0; size as usize];
            reader.read_exact(&mut name)?;
            pad(reader, size)?;
            if let Some(end) = name.iter().position(|&b| b == 0) {
                name.truncate(end);
            }
            if h.entry_type() == EntryType::GNULongLink {
                ensure!(name.is_empty(), UNEXPECTED);
            } else {
                long_name = if name.is_empty() {
                    None
                } else {
                    Some(String::from_utf8(name)?)
                };
            }
            continue;
        }
        ensure!(
            h.entry_type() == EntryType::Regular && h.link_name_bytes().is_none(),
            UNEXPECTED
        );
        let raw = h.path_bytes();
        let name = if let Some(long) = long_name.take() {
            long
        } else {
            std::str::from_utf8(&raw)?.to_owned()
        };
        let file = remaining.remove(name.as_str()).context(UNEXPECTED)?;
        ensure!(file.size as u64 == size, UNEXPECTED);
        // Use only the prevalidated spelling from the pinned manifest.
        let mut out = root.create(&file.path)?;
        let mut digest = Sha256::new();
        let mut input = reader.by_ref().take(size);
        loop {
            check(cancelled)?;
            let n = input.read(&mut buffer)?;
            if n == 0 {
                break;
            }
            out.write_all(&buffer[..n])?;
            digest.update(&buffer[..n]);
        }
        ensure!(
            input.limit() == 0 && format!("{:x}", digest.finalize()) == file.sha256,
            "guest bundle file integrity mismatch"
        );
        storage::seal(out, file.executable)?;
        pad(reader, size)?;
    }
    if !remaining.is_empty() || long_name.is_some() {
        bail!(INTEGRITY);
    }
    Ok(())
}

pub(super) fn verify(
    cancelled: &dyn Fn() -> bool,
    archive: impl Read,
    manifest: &Manifest,
    bundle: &Bundle,
) -> Result<()> {
    let source = Compressed {
        archive: archive.take(MAX_ARCHIVE_BYTES as u64 + 1),
        cancelled,
        digest: Sha256::new(),
    };
    let mut reader = MultiGzDecoder::new(source);
    let root = Root::open(
        bundle
            .directory
            .as_ref()
            .context("guest bundle is closed")?
            .path(),
    )?;
    unpack(&mut reader, root, bundle, cancelled)?;
    let compressed = reader.into_inner();
    ensure!(
        compressed.archive.limit() > 0
            && format!("{:x}", compressed.digest.finalize()) == manifest.archive_sha256,
        INTEGRITY
    );
    Ok(check(cancelled)?)
}
