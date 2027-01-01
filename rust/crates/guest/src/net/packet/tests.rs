use super::*;
type Endpoint = ([u8; 6], Ipv4Addr, u16);

pub(crate) fn test_frame(src: Endpoint, dst: Endpoint, payload: &[u8]) -> Vec<u8> {
    fixture(src, dst, &[], payload)
}
fn fixture(src: Endpoint, dst: Endpoint, options: &[u8], payload: &[u8]) -> Vec<u8> {
    let mut b = vec![0; 54];
    b.extend(options);
    b.extend(payload);
    b[..6].copy_from_slice(&dst.0);
    b[6..12].copy_from_slice(&src.0);
    b[12] = 8;
    b[14] = 0x45;
    let total = (b.len() - 14) as u16;
    b[16..18].copy_from_slice(&total.to_be_bytes());
    b[22] = 64;
    b[23] = 6;
    b[26..30].copy_from_slice(&src.1.octets());
    b[30..34].copy_from_slice(&dst.1.octets());
    b[34..36].copy_from_slice(&src.2.to_be_bytes());
    b[36..38].copy_from_slice(&dst.2.to_be_bytes());
    b[38..46].copy_from_slice(&0x1234567887654321u64.to_be_bytes());
    b[46] = ((20 + options.len()) as u8 / 4) << 4;
    b[47] = 2;
    b[48] = 16;
    repair(&mut b);
    b
}
fn repair(b: &mut [u8]) {
    fn checksum(data: &[u8]) -> [u8; 2] {
        let mut sum = 0u16;
        for (i, x) in data.iter().enumerate() {
            let (v, carry) = sum.overflowing_add(u16::from(*x) << if i % 2 == 0 { 8 } else { 0 });
            sum = v + u16::from(carry);
        }
        (!sum).to_be_bytes()
    }
    b[24..26].fill(0);
    b[50..52].fill(0);
    let ip = checksum(&b[14..34]);
    b[24..26].copy_from_slice(&ip);
    let mut pseudo = b[26..34].to_vec();
    pseudo.extend([0, 6]);
    pseudo.extend(((b.len() - 34) as u16).to_be_bytes());
    pseudo.extend(&b[34..]);
    b[50..52].copy_from_slice(&checksum(&pseudo));
}

const SRC: Endpoint = ([2, 6, 7, 8, 9, 10], Ipv4Addr::new(10, 0, 0, 1), 12345);
const DST: Endpoint = ([2, 1, 2, 3, 4, 5], Ipv4Addr::new(10, 0, 0, 2), 80);
#[test]
fn tuple_owns_values_and_ignores_ethernet_padding() {
    for n in 0..=3 {
        let mut b = fixture(
            SRC,
            DST,
            &[
                2, 4, 5, 180, 4, 2, 8, 10, 0, 0, 0, 1, 0, 0, 0, 0, 1, 3, 3, 7,
            ],
            &[1, 2, 3][..n],
        );
        b.extend([0; 4]);
        let p = parse_tcp_frame(&b).unwrap();
        b.fill(0);
        assert_eq!(
            p,
            TcpPacket {
                source_mac: SRC.0,
                destination_mac: DST.0,
                source_ip: SRC.1,
                destination_ip: DST.1,
                source_port: SRC.2,
                destination_port: DST.2,
                sequence: 0x12345678,
                acknowledgment: 0x87654321,
                flags: 2,
                window: 4096,
                payload_length: n
            }
        );
    }
}
#[test]
fn reject_bad_headers_even_with_correct_checksums() {
    for (index, value) in [
        (12, 0x81),
        (12, 0x86),
        (14, 0x46),
        (14, 0x65),
        (23, 17),
        (22, 0),
        (17, 39),
        (16, 5),
        (20, 0x80),
        (20, 0x20),
        (21, 1),
        (34, 0),
        (37, 0),
        (46, 0x40),
        (46, 0xf0),
        (46, 0x51),
    ] {
        let mut b = test_frame(SRC, DST, &[]);
        b[index] = value;
        if index == 34 {
            b[35] = 0;
        }
        repair(&mut b);
        assert_eq!(parse_tcp_frame(&b), Err(PacketError), "{index}");
    }
}
#[test]
fn checksums_include_peer_and_odd_tail() {
    let mut b = test_frame(SRC, DST, &[1, 2, 3]);
    b[20] = 0x40;
    repair(&mut b);
    parse_tcp_frame(&b).unwrap();
    for n in 0..b.len() {
        assert!(parse_tcp_frame(&b[..n]).is_err());
    }
    for i in [24, 50, 56] {
        b[i] ^= 1;
        assert!(parse_tcp_frame(&b).is_err());
        b[i] ^= 1;
    }
    let mut altered = b.clone();
    altered[26] ^= 1;
    repair(&mut altered);
    altered[50..52].copy_from_slice(&b[50..52]);
    assert!(parse_tcp_frame(&altered).is_err());
    b.resize(1515, 0);
    assert!(parse_tcp_frame(&b).is_err());
}
#[test]
fn option_lengths_duplicates_padding_and_flags() {
    for opt in [
        [0, 0, 0, 0],
        [1, 1, 1, 1],
        [2, 4, 5, 180],
        [3, 3, 14, 0],
        [4, 2, 0, 0],
    ] {
        let mut b = fixture(SRC, DST, &opt, &[]);
        parse_tcp_frame(&b).unwrap();
        b[47] = 16;
        repair(&mut b);
        assert_eq!(parse_tcp_frame(&b).is_ok(), opt[0] < 2);
    }
    for opt in [
        [0, 1, 0, 0],
        [2, 0, 0, 0],
        [2, 1, 0, 0],
        [2, 5, 0, 0],
        [2, 4, 0, 0],
        [3, 3, 15, 0],
        [4, 2, 4, 2],
        [8, 2, 0, 0],
        [30, 2, 0, 0],
        [1, 1, 1, 2],
    ] {
        assert!(parse_tcp_frame(&fixture(SRC, DST, &opt, &[])).is_err());
    }
    let mut b = fixture(SRC, DST, &[5, 10, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0], &[]);
    for flags in [2, 0, 16, 18] {
        b[47] = flags;
        repair(&mut b);
        assert_eq!(parse_tcp_frame(&b).is_ok(), flags == 16);
    }
}
