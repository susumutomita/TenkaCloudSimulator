use super::*;
use std::cmp::Ordering::*;

#[test]
fn consistent_comparison_keys_and_wire_values() {
    let values = [
        B::Min,
        B::Null,
        B::Double(f64::NAN),
        B::Double(f64::NEG_INFINITY),
        B::Int(-2),
        B::Long(i64::MAX),
        B::Long(1 << 53),
        B::Long((1 << 53) + 1),
        B::Double(-0.),
        B::Int(0),
        B::Double(0.5),
        B::Double(0.1),
        B::Double(1.0),
        B::Double(1e300),
        B::Double(f64::from_bits(1)),
        B::Double(f64::INFINITY),
        B::Decimal(6174 << 49, 100),
        B::Decimal(6175 << 49, 1),
        B::Decimal(0x7c00 << 48, 0),
        B::Decimal(0xf800 << 48, 0),
        B::Decimal(1 << 63, 1),
        B::Decimal(12287 << 49, 7),
        B::Decimal(0, 1),
        B::String("a\0雪".into()),
        B::Doc(vec![("x".into(), B::Int(1))]),
        B::Array(vec![B::Null]),
        B::Id([1; 12]),
        B::Binary(2, vec![0, 255]),
        B::Date(-1),
        B::Stamp(1 << 63),
        B::Bool(true),
        B::Regex("a".into(), "i".into()),
        B::Max,
    ];
    for a in &values {
        for b in &values {
            let cmp = compare(a, b);
            assert_eq!(cmp, compare(b, a).reverse());
            assert_eq!(cmp == Equal, key(a) == key(b));
            for c in &values {
                if cmp != Greater && compare(b, c) != Greater {
                    assert_ne!(compare(a, c), Greater);
                }
            }
            let raw = encode(&vec![("x".into(), a.clone()), ("x".into(), b.clone())]).unwrap();
            let doc = decode(&raw).unwrap();
            assert_eq!(compare(get(&doc, "x"), a), Equal);
            assert_eq!(encode(&doc).unwrap(), raw);
        }
    }
    assert_eq!(compare(&B::Decimal(6175 << 49, 1), &B::Double(0.1)), Less);
    assert_eq!(compare(&B::Decimal(6174 << 49, 100), &B::Int(1)), Equal);
    assert_eq!(
        compare(&B::Long((1 << 53) + 1), &B::Double((1u64 << 53) as f64)),
        Greater
    );
    assert_eq!(key(&B::Int(-70)), b"\x03\x06-7,1,1");
    assert_eq!(key(&B::Empty), key(&B::None));
}
#[test]
fn depth_size_and_envelope() {
    let mut doc = vec![];
    for _ in 1..200 {
        doc = vec![("a".into(), B::Doc(doc))];
    }
    let bytes = encode(&doc).unwrap();
    assert_eq!(encode(&decode(&bytes).unwrap()).unwrap(), bytes);
    assert!(matches!(
        encode_limit(&doc, bytes.len() - 1),
        Err(Error(17419, _))
    ));
    doc = vec![("a".into(), B::Doc(doc))];
    assert!(matches!(encode(&doc), Err(Error(15, _))));
    assert!(matches!(decode(&reply(&doc).unwrap()), Err(Error(15, _))));
    for _ in 0..3 {
        doc = vec![("a".into(), B::Doc(doc))];
    }
    assert!(reply(&doc).is_ok());
    assert!(matches!(
        reply(&vec![("a".into(), B::Doc(doc))]),
        Err(Error(15, _))
    ));
}

#[test]
fn rejects_invalid_values_and_accepts_raw_reply_documents() {
    for raw in [
        &[0u8][..],
        &[5, 0, 0, 0, 1],
        &[8, 0, 0, 0, 8, 0, 2, 0],
        &[7, 0, 0, 0, 6, 0, 0],
        &[8, 0, 0, 0, 10, 255, 0, 0],
        &[11, 0, 0, 0, 2, 0, 255, 255, 255, 255, 0],
    ] {
        assert!(matches!(decode(raw), Err(Error(11603, _))));
    }
    for b in [B::None, B::Empty] {
        assert!(encode(&vec![("".into(), b)]).is_err());
    }
    assert!(matches!(
        encode(&vec![("x\0".into(), B::Null)]),
        Err(Error(2, _))
    ));
    let raw = vec![5, 0, 0, 0, 0];
    let mut msg = reply(&vec![("v".into(), B::Raw(raw.clone()))]).unwrap();
    let size = msg.len();
    msg.extend(raw);
    assert!(decode(&msg).is_err());
    assert_eq!(
        document(&msg).unwrap(),
        (vec![("v".into(), B::Doc(vec![]))], size)
    );
}
