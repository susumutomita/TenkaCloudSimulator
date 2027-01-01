use super::*;

fn frame(op: i32, body: &[u8]) -> Vec<u8> {
    let mut msg = Vec::new();
    for n in [16 + body.len() as i32, -7, 0, op] {
        msg.extend(n.to_le_bytes());
    }
    msg.extend(body);
    msg
}
fn ping() -> Vec<u8> {
    bson::encode(&vec![("hello".into(), B::Int(1))]).unwrap()
}
fn modern(flags: u32) -> Vec<u8> {
    let mut data = flags.to_le_bytes().to_vec();
    data.push(0);
    data.extend(ping());
    data
}

#[test]
fn checksum_silent_and_replies() {
    assert_eq!(checksum(&[], b"123456789"), 0xe3069283);
    let mut body = modern(3);
    body.extend([0; 4]);
    let mut data = frame(MSG, &body);
    let end = data.len() - 4;
    let crc = checksum(&data[..16], &data[16..end]);
    data[end..].copy_from_slice(&crc.to_le_bytes());
    let m = read(&mut &data[..]).unwrap();
    assert!(m.silent);
    assert_eq!(m.id, -7);
    assert_eq!(m.size, body.len());
    data[end] ^= 1;
    assert!(read(&mut &data[..]).is_err());
    let m = read(&mut frame(MSG, &modern(1 << 16)).as_slice()).unwrap();
    let mut out = vec![];
    reply(&mut out, &m, &ping(), 0).unwrap();
    assert_eq!(&out[8..12], &(-7i32).to_le_bytes());
    assert_eq!(&out[16..], modern(0));
}
#[test]
fn legacy_query_and_limits() {
    let mut body = vec![0; 4];
    body.extend(b"admin.$cmd\0");
    body.extend([0; 8]);
    body.extend(ping());
    let data = frame(QUERY, &body);
    let m = read(&mut data.as_slice()).unwrap();
    assert!(m.old);
    let mut out = vec![];
    reply(&mut out, &m, &ping(), 0).unwrap();
    assert_eq!(&out[12..16], &1i32.to_le_bytes());
    assert_eq!(&out[32..36], &1i32.to_le_bytes());
    assert_eq!(&out[36..], ping());
    let big = frame(MSG, &vec![0; 16385]);
    let mut input = big.as_slice();
    assert!(read_with(&mut input, false, |_| panic!()).is_err());
    assert_eq!(input.len(), 16385);
    assert!(read_with(&mut data.as_slice(), true, |_| false).is_err());
}

#[test]
fn sequences_join_body_once() {
    let mut body = modern(0);
    let mut seq = vec![1];
    seq.extend((6 + ping().len() as i32).to_le_bytes());
    seq.extend(b"x\0");
    seq.extend(ping());
    body.extend(&seq);
    let m = read(&mut frame(MSG, &body).as_slice()).unwrap();
    assert_eq!(
        bson::get(&m.body, "x"),
        &B::Array(vec![B::Doc(bson::decode(&ping()).unwrap())])
    );
    body.extend(seq);
    assert!(read(&mut frame(MSG, &body).as_slice()).is_err());
    for bytes in [vec![0; 5], modern(4), modern(0)[..9].to_vec()] {
        let e = read(&mut frame(MSG, &bytes).as_slice()).unwrap_err();
        let problem = e
            .get_ref()
            .unwrap()
            .downcast_ref::<ProtocolError>()
            .unwrap();
        assert!(problem.fatal);
        assert_eq!(problem.message.id, -7);
        assert_eq!(problem.error.0, 11603);
    }
}
