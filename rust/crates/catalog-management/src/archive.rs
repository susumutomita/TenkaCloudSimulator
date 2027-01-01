//! Gzip files and zip archives with the bytes that Go's writers give them, so
//! that their sizes and hashes stay what they were.
use flate2::Crc;
use tenka_sim_rules::aws::deflate::{Level, compress};
use time::OffsetDateTime;

pub(crate) mod unzip;

const LOCAL: &[u8] = b"PK\x03\x04";
const CENTRAL: &[u8] = b"PK\x01\x02";
const DESCRIPTOR: &[u8] = b"PK\x07\x08";
const END: &[u8] = b"PK\x05\x06";
const VERSION: u16 = 20;
const STREAMED: u16 = 1 << 3;
const UTF8: u16 = 1 << 11;
const DEFLATED: u16 = 8;

fn sum(data: &[u8]) -> u32 {
    let mut crc = Crc::new();
    crc.update(data);
    crc.sum()
}

pub(crate) fn gzip(data: &[u8]) -> Vec<u8> {
    // No name and no time, from an unknown system.
    let mut out = b"\x1f\x8b\x08\0\0\0\0\0\0\xff".to_vec();
    out.extend(compress(data, Level::Default));
    out.extend(sum(data).to_le_bytes());
    out.extend((data.len() as u32).to_le_bytes());
    out
}

/// A file to pack.
pub(crate) struct Part<'a> {
    pub name: &'a str,
    pub data: &'a [u8],
    pub modified: Option<OffsetDateTime>,
}

/// The fields of the headers that describe a packed file.
struct Packed {
    flags: u16,
    /// The time and the date of MS-DOS.
    modified: [u16; 2],
    extra: Vec<u8>,
    sums: [u32; 3],
    offset: u32,
}

/// Names that code page 437 shares with its local variants need no flag.
fn plain(name: &str) -> bool {
    name.bytes()
        .all(|b| (0x20..0x7e).contains(&b) && b != b'\\')
}

fn modified(time: OffsetDateTime) -> ([u16; 2], Vec<u8>) {
    let date = i32::from(time.day())
        + (i32::from(u8::from(time.month())) << 5)
        + ((time.year() - 1980) << 9);
    let clock = (u16::from(time.second()) / 2)
        + (u16::from(time.minute()) << 5)
        + (u16::from(time.hour()) << 11);
    let mut extra = b"UT\x05\0\x01".to_vec();
    extra.extend((time.unix_timestamp() as u32).to_le_bytes());
    ([clock, date as u16], extra)
}

/// An archive in which the sizes follow the data, as in every archive that is
/// written as a stream.
pub(crate) fn zip(parts: &[Part<'_>]) -> std::io::Result<Vec<u8>> {
    let large = |_| std::io::Error::other("the archive is too large");
    let size = |length: usize| u32::try_from(length).map_err(large);
    let short = |length: usize| u16::try_from(length).map_err(large);
    let put = |out: &mut Vec<u8>, values: &[u16]| {
        out.extend(values.iter().flat_map(|value| value.to_le_bytes()));
    };
    let wide = |out: &mut Vec<u8>, values: &[u32]| {
        out.extend(values.iter().flat_map(|value| value.to_le_bytes()));
    };
    let (mut out, mut packed) = (Vec::new(), Vec::new());
    for part in parts {
        let (modified, extra) = part.modified.map(modified).unwrap_or_default();
        let data = compress(part.data, Level::Archive);
        let one = Packed {
            flags: STREAMED | if plain(part.name) { 0 } else { UTF8 },
            modified,
            extra,
            sums: [sum(part.data), size(data.len())?, size(part.data.len())?],
            offset: size(out.len())?,
        };
        out.extend(LOCAL);
        put(&mut out, &[VERSION, one.flags, DEFLATED]);
        put(&mut out, &one.modified);
        wide(&mut out, &[0; 3]);
        put(
            &mut out,
            &[short(part.name.len())?, short(one.extra.len())?],
        );
        out.extend(part.name.as_bytes());
        out.extend(&one.extra);
        out.extend(data);
        out.extend(DESCRIPTOR);
        wide(&mut out, &one.sums);
        packed.push(one);
    }
    let directory = size(out.len())?;
    for (part, one) in parts.iter().zip(&packed) {
        out.extend(CENTRAL);
        put(&mut out, &[VERSION, VERSION, one.flags, DEFLATED]);
        put(&mut out, &one.modified);
        wide(&mut out, &one.sums);
        put(
            &mut out,
            &[short(part.name.len())?, short(one.extra.len())?],
        );
        put(&mut out, &[0; 3]);
        wide(&mut out, &[0, one.offset]);
        out.extend(part.name.as_bytes());
        out.extend(&one.extra);
    }
    let length = size(out.len())? - directory;
    let count = short(parts.len())?;
    out.extend(END);
    put(&mut out, &[0, 0, count, count]);
    wide(&mut out, &[length, directory]);
    put(&mut out, &[0]);
    Ok(out)
}
