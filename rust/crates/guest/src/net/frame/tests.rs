use super::*;

fn wire(frame: &[u8]) -> Vec<u8> {
    let mut b = (frame.len() as u32).to_be_bytes().to_vec();
    b.extend(frame);
    b
}

#[test]
fn every_cut_of_the_stream_gives_the_same_frames() {
    let frames: Vec<Vec<u8>> = [14, 42, 60, 1500, 1514]
        .into_iter()
        .enumerate()
        .map(|(i, n)| vec![i as u8; n])
        .collect();
    let stream: Vec<u8> = frames.iter().flat_map(|f| pack(f).unwrap()).collect();
    assert_eq!(
        stream,
        frames.iter().flat_map(|f| wire(f)).collect::<Vec<_>>()
    );
    for cut in 1..40 {
        let (mut held, mut seen) = (Vec::new(), Vec::new());
        for part in stream.chunks(cut) {
            held.extend(part);
            let mut rest = &held[..];
            while let Some(frame) = split(&mut rest).unwrap() {
                seen.push(frame.to_vec());
            }
            let used = held.len() - rest.len();
            held.drain(..used);
        }
        assert!(held.is_empty() && seen == frames, "{cut}");
    }
}

#[test]
fn a_length_out_of_bounds_ends_the_stream() {
    for size in [0, 1, 13, 1515, 65536, u32::MAX] {
        let mut b = size.to_be_bytes().to_vec();
        b.extend(wire(&[0; 14]));
        assert_eq!(split(&mut &b[..]), Err(SizeError));
    }
    for n in [0, 13, 1515] {
        assert_eq!(pack(&vec![0; n]), Err(SizeError));
    }
}
