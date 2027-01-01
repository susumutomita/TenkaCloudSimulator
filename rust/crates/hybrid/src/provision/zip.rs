//! Reads and writes ZIP archives byte for byte as Go's archive/zip does. The digest of
//! an archive names a layer, so another spelling of the same files would publish the
//! layer once more.
mod read;
mod write;

pub(super) use read::Archive;
pub(super) use write::Writer;

const MAX_16: u64 = 0xffff;
const MAX_32: u64 = 0xffff_ffff;
const FORMAT: &str = "zip: not a valid zip file";
const TRUNCATED: &str = "unexpected EOF";
const END: &str = "EOF";

const STORE: u16 = 0;
const DEFLATE: u16 = 8;
/// The sizes of an entry follow its data.
const DESCRIPTOR: u16 = 0x8;

pub(super) type Result<T = ()> = std::result::Result<T, String>;

fn fail<T>(text: &str) -> Result<T> {
    Err(text.into())
}

pub fn is_archive(data: &[u8]) -> bool {
    Archive::new(data).is_ok()
}

/// What the directory of an archive says about a file.
#[derive(Clone, Default)]
pub(super) struct Entry {
    creator: u16,
    reader: u16,
    pub flags: u16,
    method: u16,
    time: u16,
    date: u16,
    crc32: u32,
    compressed: u64,
    pub uncompressed: u64,
    pub name: Vec<u8>,
    pub extra: Vec<u8>,
    comment: Vec<u8>,
    external: u32,
    offset: i64,
}

impl Entry {
    fn is_zip64(&self) -> bool {
        self.compressed >= MAX_32 || self.uncompressed >= MAX_32
    }

    fn is_folder(&self) -> bool {
        self.name.ends_with(b"/")
    }
}
