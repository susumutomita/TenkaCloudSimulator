//! Only the two fixed build-time assets are read. Missing files do not
//! trigger host binary lookup, download, or platform fallback.
use super::*;

/// A trusted embedded file can carry independent stat, read and close errors.
pub trait Asset: Read {
    /// Regular-file flag and length in bytes.
    fn stat(&self) -> Result<(bool, i64)>;
    fn close(self) -> Result<()>;
}

pub trait Assets {
    type Reader<'a>: Asset
    where
        Self: 'a;
    fn open(&self, name: &str) -> Result<Self::Reader<'_>>;
}

impl Asset for &[u8] {
    fn stat(&self) -> Result<(bool, i64)> {
        Ok((true, self.len().try_into()?))
    }
    fn close(self) -> Result<()> {
        Ok(())
    }
}

impl Assets for BTreeMap<&str, &[u8]> {
    type Reader<'a>
        = &'a [u8]
    where
        Self: 'a;
    fn open(&self, name: &str) -> Result<Self::Reader<'_>> {
        self.get(name)
            .copied()
            .with_context(|| format!("missing guest bundle asset {name}"))
    }
}

fn load<T>(
    assets: &impl Assets,
    name: &str,
    max: i64,
    rollback: impl FnOnce(T) -> Result<()>,
    read: impl FnOnce(&mut dyn Read) -> Result<T>,
) -> Result<T> {
    let mut file = assets.open(name)?;
    let result = file.stat().and_then(|(regular, length)| {
        ensure!(
            regular && (0..=max).contains(&length),
            "invalid guest bundle asset type or size"
        );
        read(&mut file)
    });
    match (result, file.close()) {
        (Ok(value), Ok(())) => Ok(value),
        (Err(e), Ok(())) => Err(e),
        (Ok(value), Err(close)) => match rollback(value) {
            Ok(()) => Err(close),
            Err(cleanup) => Err(close.context(format!("guest bundle cleanup: {cleanup}"))),
        },
        (Err(e), Err(close)) => Err(e.context(format!("guest asset close: {close}"))),
    }
}

pub fn extract_fs(
    cancelled: &dyn Fn() -> bool,
    parent: &Path,
    assets: &impl Assets,
) -> Result<Bundle> {
    check(cancelled)?;
    let manifest = load(
        assets,
        "manifest.json",
        MAX_MANIFEST_BYTES as i64,
        |_| Ok(()),
        |input| {
            let mut raw = Vec::new();
            let mut buffer = [0; 8192];
            let mut bounded = input.take(MAX_MANIFEST_BYTES as u64 + 1);
            loop {
                check(cancelled)?;
                let n = bounded.read(&mut buffer)?;
                if n == 0 {
                    break;
                }
                raw.extend_from_slice(&buffer[..n]);
            }
            ensure!(
                raw.len() <= MAX_MANIFEST_BYTES,
                "guest bundle manifest too large"
            );
            let mut json = serde_json::Deserializer::from_slice(&raw);
            let manifest: Manifest = serde::Deserialize::deserialize(&mut json)?;
            json.end().context("trailing guest bundle manifest data")?;
            Ok(manifest)
        },
    )?;
    load(
        assets,
        "assets.tar.gz",
        MAX_ARCHIVE_BYTES,
        |mut bundle: Bundle| bundle.close(),
        |archive| extract(cancelled, parent, archive, &manifest),
    )
}
