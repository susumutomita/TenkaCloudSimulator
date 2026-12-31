//! Fixed ISO 9660 layout with Rock Ridge names. The bounded inputs fit in
//! 31 sectors including both path tables and a single root directory.
const SECTOR: usize = 2048;
const ROOT: usize = 20;
const META: usize = 21;
const USER: usize = 22;

fn both16(dst: &mut [u8], value: u16) {
    dst[..2].copy_from_slice(&value.to_le_bytes());
    dst[2..4].copy_from_slice(&value.to_be_bytes());
}
fn both32(dst: &mut [u8], value: usize) {
    let value = value as u32;
    dst[..4].copy_from_slice(&value.to_le_bytes());
    dst[4..8].copy_from_slice(&value.to_be_bytes());
}

fn record(name: &[u8], extent: usize, size: usize, directory: bool, system: &[u8]) -> Vec<u8> {
    let offset = (33 + name.len()).next_multiple_of(2);
    let mut out = vec![0; offset + system.len()];
    out[0] = out.len() as u8;
    both32(&mut out[2..], extent);
    both32(&mut out[10..], size);
    out[18..25].copy_from_slice(&[70, 1, 1, 0, 0, 0, 0]);
    if directory {
        out[25] = 2;
    }
    both16(&mut out[28..], 1);
    out[32] = name.len() as u8;
    out[33..33 + name.len()].copy_from_slice(name);
    out[offset..].copy_from_slice(system);
    out
}

fn posix(directory: bool) -> [u8; 41] {
    let mut rr = [0; 41];
    rr[..9].copy_from_slice(b"RR\x05\x01\x01PX\x24\x01");
    let (mode, links) = if directory {
        (0o40555, 2)
    } else {
        (0o100444, 1)
    };
    both32(&mut rr[9..], mode);
    both32(&mut rr[17..], links);
    rr
}

fn file(name: &[u8], alias: &[u8], block: usize, size: usize) -> Vec<u8> {
    let mut rr = posix(false).to_vec();
    rr[4] |= 8;
    rr.extend_from_slice(&[b'N', b'M', (5 + alias.len()) as u8, 1, 0]);
    rr.extend_from_slice(alias);
    record(name, block, size, false, &rr)
}

fn descriptors(image: &mut [u8], volume: usize) {
    let p = &mut image[16 * SECTOR..17 * SECTOR];
    p[..7].copy_from_slice(b"\x01CD001\x01");
    p[8..72].fill(b' ');
    p[8..18].copy_from_slice(b"TENKACLOUD");
    p[40..46].copy_from_slice(b"cidata");
    both32(&mut p[80..], volume);
    both16(&mut p[120..], 1);
    both16(&mut p[124..], 1);
    both16(&mut p[128..], SECTOR as u16);
    both32(&mut p[132..], 10);
    p[140..144].copy_from_slice(&18u32.to_le_bytes());
    p[148..152].copy_from_slice(&19u32.to_be_bytes());
    p[156..190].copy_from_slice(&record(&[0], ROOT, SECTOR, true, &[]));
    p[190..813].fill(b' ');
    let app = b"TENKACLOUD GUEST SEED";
    p[574..574 + app.len()].copy_from_slice(app);
    for start in [813, 830] {
        p[start..start + 16].copy_from_slice(b"1970010100000000");
    }
    for start in [847, 864] {
        p[start..start + 16].fill(b'0');
    }
    p[881] = 1;
    image[17 * SECTOR..17 * SECTOR + 7].copy_from_slice(b"\xffCD001\x01");
    // Type L and M path tables both reference the root.
    let le = &mut image[18 * SECTOR..];
    le[0] = 1;
    le[2..6].copy_from_slice(&(ROOT as u32).to_le_bytes());
    le[6..8].copy_from_slice(&1u16.to_le_bytes());
    let be = &mut image[19 * SECTOR..];
    be[0] = 1;
    be[2..6].copy_from_slice(&(ROOT as u32).to_be_bytes());
    be[6..8].copy_from_slice(&1u16.to_be_bytes());
}

pub(super) fn image(metadata: &[u8], data: &[u8], network: &[u8]) -> Vec<u8> {
    let net = USER + data.len().div_ceil(SECTOR);
    let volume = net + network.len().div_ceil(SECTOR);
    let mut image = vec![0; volume * SECTOR];
    descriptors(&mut image, volume);
    let mut rr = b"SP\x07\x01\xbe\xef\x00".to_vec();
    rr.extend(posix(true));
    rr.extend_from_slice(b"ER\x12\x01\x0a\0\0\x01RRIP_1991A");
    // Sorted directory entries, independent of the order of extents.
    let mut dir = record(&[0], ROOT, SECTOR, true, &rr);
    dir.extend(record(&[1], ROOT, SECTOR, true, &posix(true)));
    dir.extend(file(b"META_DAT.;1", b"meta-data", META, metadata.len()));
    if !network.is_empty() {
        dir.extend(file(b"NETWORK.;1", b"network-config", net, network.len()));
    }
    dir.extend(file(b"USER_DAT.;1", b"user-data", USER, data.len()));
    for (block, bytes) in [
        (ROOT, dir.as_slice()),
        (META, metadata),
        (USER, data),
        (net, network),
    ] {
        let start = block * SECTOR;
        image[start..start + bytes.len()].copy_from_slice(bytes);
    }
    image
}
