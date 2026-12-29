//! Read local headers from the one stdlib.zip whose digest the worker has
//! already checked. This is never used for user archives. The native ZIP
//! dependency would pull in a browser JS binding for its random source.
use crate::tree::Tree;
use anyhow::{Context, Result, ensure};
use flate2::{Crc, read::DeflateDecoder};
use std::{collections::BTreeSet, io::Read};

fn word(bytes: &[u8]) -> usize {
    usize::from(u16::from_le_bytes([bytes[0], bytes[1]]))
}
fn dword(bytes: &[u8]) -> u32 {
    u32::from_le_bytes([bytes[0], bytes[1], bytes[2], bytes[3]])
}
fn take<'a>(data: &mut &'a [u8], size: usize) -> Result<&'a [u8]> {
    data.split_off(..size).context("truncated library")
}

pub(crate) fn library(archive: &[u8]) -> Result<Tree> {
    let end = archive.last_chunk::<22>().context("missing directory")?;
    ensure!(
        &end[..4] == b"PK\x05\x06" && end[4..8] == [0; 4] && word(&end[20..]) == 0,
        "unexpected library directory"
    );
    let count = word(&end[10..]);
    let size = dword(&end[12..]) as usize;
    let offset = dword(&end[16..]) as usize;
    ensure!(
        count == 518
            && word(&end[8..]) == count
            && offset.checked_add(size) == Some(archive.len() - 22),
        "unexpected library size"
    );
    let mut files = &archive[..offset];
    let mut tree = Tree::default();
    let mut names = BTreeSet::new();
    let mut remaining = 9_952_613usize;
    for _ in 0..count {
        let hdr = take(&mut files, 30)?;
        ensure!(
            &hdr[..4] == b"PK\x03\x04" && word(&hdr[6..]) == 0,
            "unexpected library entry"
        );
        let method = word(&hdr[8..]);
        let crc = dword(&hdr[14..]);
        let compressed = dword(&hdr[18..]) as usize;
        let expanded = dword(&hdr[22..]) as usize;
        remaining = remaining
            .checked_sub(expanded)
            .context("library size exceeded")?;
        let name = std::str::from_utf8(take(&mut files, word(&hdr[26..]))?)?;
        take(&mut files, word(&hdr[28..]))?;
        let data = take(&mut files, compressed)?;
        ensure!(names.insert(name), "duplicate library entry");
        if name == "lib-dynload/" {
            ensure!(
                method == 0 && data.is_empty() && expanded == 0 && crc == 0,
                "unexpected directory"
            );
            tree.directory("python/lib/python3.12/lib-dynload");
            continue;
        }
        ensure!(
            method == 8
                && !name.contains(['\\', '\0'])
                && name.split('/').all(|p| !matches!(p, "" | "." | "..")),
            "invalid library path"
        );
        let mut inflated = Vec::with_capacity(expanded);
        let mut decoder = DeflateDecoder::new(data);
        decoder
            .by_ref()
            .take(expanded as u64 + 1)
            .read_to_end(&mut inflated)?;
        let mut check = Crc::new();
        check.update(&inflated);
        ensure!(
            decoder.total_in() == compressed as u64
                && inflated.len() == expanded
                && check.sum() == crc,
            "invalid library entry"
        );
        tree.insert(&format!("python/lib/python3.12/{name}"), inflated);
    }
    ensure!(remaining == 0 && files.is_empty(), "library size changed");
    Ok(tree)
}

#[cfg(all(test, not(target_family = "wasm")))]
#[test]
fn pinned_tree_matches_native_extraction() -> Result<()> {
    use crate::tree::{Files, Node};
    use std::sync::Arc;
    const ZIP: &[u8] = include_bytes!("../../../../internal/workload/python/assets/stdlib.zip");
    let mount = |t| Files([Arc::new(t), Arc::default()]);
    let native = mount(Tree::library(ZIP)?);
    let worker = mount(library(ZIP)?);
    let mut paths = vec![String::new()];
    while let Some(path) = paths.pop() {
        match (native.find(&path), worker.find(&path)) {
            (Some(Node::Directory), Some(Node::Directory)) => {
                assert_eq!(worker.list(&path), native.list(&path));
                for (name, _) in native.list(&path) {
                    paths.push(if path.is_empty() {
                        name
                    } else {
                        format!("{path}/{name}")
                    })
                }
            }
            (Some(Node::File(a)), Some(Node::File(b))) => assert!(a == b, "file {path}"),
            _ => anyhow::bail!("file type mismatch for {path}"),
        }
    }
    let mut bad = ZIP.to_vec();
    bad[14] ^= 1;
    assert!(library(&bad).is_err());
    assert!(library(&ZIP[..ZIP.len() - 1]).is_err());
    Ok(())
}
