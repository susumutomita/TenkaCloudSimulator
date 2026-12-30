use super::*;

#[test]
fn binary_arguments_fragmentation_and_pipelining() {
    let frame = b"*+003\r\n$1\r\nX\r\n$-0\r\n\r\n$4\r\n\0\xff\r\n\r\n";
    for prefix in 0..frame.len() {
        assert_eq!(parse(&frame[..prefix]), Ok(None));
    }
    let mut input = frame.to_vec();
    input.extend_from_slice(b"*0\r\n");
    let (args, used) = parse(&input).unwrap().unwrap();
    assert_eq!(args, [b"X".to_vec(), vec![], b"\0\xff\r\n".to_vec()]);
    assert_eq!(used, frame.len());
    assert_eq!(parse(&input[used..]), Ok(Some((vec![], 4))));
}

#[test]
fn lengths_bound_individual_lines_count_and_total_argument_bytes() {
    for invalid in [
        "PING\r\n",
        "*1\n",
        "*1\r\n+OK\r\n",
        "*-1\r\n",
        "*10001\r\n",
        "*1\r\n$-1\r\n",
        "*1\r\n$1\r\nx\r!",
        "* 1\r\n",
        "*1\r\n$1048577\r\n",
        "*999999999999999999999999999999999\r\n",
    ] {
        assert_eq!(parse(invalid.as_bytes()), Err(Error::Protocol));
    }
    let mut line = vec![b'0'; MAX_LINE];
    line[0] = b'*';
    assert_eq!(parse(&line[..MAX_LINE - 1]), Ok(None));
    assert_eq!(parse(&line), Err(Error::Protocol));
    line[MAX_LINE - 2..].copy_from_slice(b"\r\n");
    assert_eq!(parse(&line), Ok(Some((vec![], MAX_LINE))));
    let many = format!("*10000\r\n{}", "$0\r\n\r\n".repeat(MAX_ARGS));
    assert_eq!(parse(many.as_bytes()).unwrap().unwrap().0.len(), MAX_ARGS);
    let mut input = b"*2\r\n$1048576\r\n".to_vec();
    input.resize(input.len() + MAX_COMMAND, 1);
    input.extend_from_slice(b"\r\n$0\r\n\r\n");
    assert_eq!(parse(&input).unwrap().unwrap().1, input.len());
    let pos = input.len() - 5;
    input[pos] = b'1';
    assert_eq!(parse(&input), Err(Error::Protocol));
}

#[test]
fn number_uses_go_shortest_even_and_redis_thresholds() {
    for (value, expected) in [
        (-0., "-0"),
        (f64::INFINITY, "inf"),
        (f64::NEG_INFINITY, "-inf"),
        (f64::NAN, "NaN"),
        (-1e-6, "-1e-06"),
        (1e-5, "0.00001"),
        (2f64.powi(50) + 0.25, "1125899906842624.2"),
        (1e20, "100000000000000000000"),
        (1e21, "1e+21"),
    ] {
        assert_eq!(number(value), expected);
    }
}

#[test]
fn aggregate_shapes_and_binary_values_in_both_protocol_versions() {
    use Reply::*;
    let reply = Array(vec![
        Null,
        NoneArray,
        Status("OK".into()),
        Error("ERR a\r\nb".into()),
        Map(vec![Bulk(vec![0, 255]), Integer(-1)]),
        Set(vec![Float(1.5)]),
        Scores(vec![(b"a".to_vec(), f64::NEG_INFINITY)]),
        Raw(vec![b"+X".to_vec(), b"\r\n".to_vec()]),
    ]);
    assert_eq!(encode(&reply,false).unwrap(), b"*8\r\n$-1\r\n*-1\r\n+OK\r\n-ERR a  b\r\n*2\r\n$2\r\n\0\xff\r\n:-1\r\n*1\r\n$3\r\n1.5\r\n*2\r\n$1\r\na\r\n$4\r\n-inf\r\n+X\r\n");
    assert_eq!(encode(&reply,true).unwrap(), b"*8\r\n_\r\n_\r\n+OK\r\n-ERR a  b\r\n%1\r\n$2\r\n\0\xff\r\n:-1\r\n~1\r\n,1.5\r\n*1\r\n*2\r\n$1\r\na\r\n,-inf\r\n+X\r\n");
}

#[test]
fn overflow_discards_all_bytes_and_stops_charging() {
    assert_eq!(bounded(MAX_REPLY - 1, 1), Ok(MAX_REPLY));
    assert_eq!(bounded(MAX_REPLY, 1), Err(Error::ReplyLimit));
    let reply = Reply::Raw(vec![vec![0; 8192], vec![1; 8192], vec![2; 8192]]);
    let mut sizes = vec![];
    assert_eq!(
        encode_checked(&reply, false, |n| {
            sizes.push(n);
            n < 16384
        }),
        Err(Error::ReplyLimit)
    );
    assert_eq!(sizes, [8192, 16384]);
    assert_eq!(
        encode_checked(&Reply::Null, true, |_| false),
        Err(Error::ReplyLimit)
    );
}
