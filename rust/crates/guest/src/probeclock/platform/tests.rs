#![allow(
    clippy::disallowed_methods,
    reason = "test native monotonic sampling with private local fixtures"
)]
use super::*;
use std::cell::Cell;

#[test]
fn conversion_is_bounded_before_rounding() {
    let near = MAX_TICKS / 1000;
    let limit = Duration::from_millis(1);
    assert_eq!(ticks(12, 1_999_999, limit).unwrap(), 12001);
    assert_eq!(ticks(near, 0, limit).unwrap(), near * 1000);
    for (s, n) in [(-1, 0), (near + 1, 0), (1, -1), (1, 1_000_000_000)] {
        assert!(ticks(s, n, limit).is_err());
    }
    assert!(ticks(5, 0, limit + Duration::from_nanos(1)).is_err());
}

#[test]
fn native_clock_uses_platform_uptime() {
    let raw = || {
        let ts = SOURCE.now().unwrap();
        ticks(ts.tv_sec(), ts.tv_nsec(), Duration::ZERO).unwrap()
    };
    let before = raw();
    let clock = new(&[9; 48][..]).unwrap();
    let sample = clock.now_ms();
    let after = raw();
    assert!((before..=after + 1).contains(&sample));
    assert_eq!(clock.bootstrap().clock, KIND);
    assert!(new(&[9; 47][..]).is_err());
}

struct Fake<'a> {
    fail: &'static str,
    flags: FdFlags,
    closed: &'a Cell<usize>,
    data: &'a mut Vec<u8>,
}
impl Endpoint for Fake<'_> {
    fn flags(&self) -> Result<FdFlags> {
        ensure!(self.fail != "get", ERR_CLOCK);
        Ok(self.flags)
    }
    fn set_flags(&mut self, flags: FdFlags) -> Result<()> {
        ensure!(self.fail != "set", ERR_CLOCK);
        if self.fail != "missing" {
            self.flags = flags;
        }
        Ok(())
    }
    fn kind(&self) -> Result<FileType> {
        ensure!(self.fail != "stat", ERR_CLOCK);
        Ok(match self.fail {
            "regular" => FileType::RegularFile,
            "device" => FileType::CharacterDevice,
            _ => FileType::Fifo,
        })
    }
    fn emit(&mut self, raw: &[u8]) -> Result<()> {
        assert!(self.flags.contains(FdFlags::CLOEXEC));
        ensure!(self.fail != "write", ERR_CLOCK);
        self.data.extend_from_slice(raw);
        Ok(())
    }
    fn close(self) -> Result<()> {
        self.closed.set(self.closed.get() + 1);
        ensure!(self.fail != "close", ERR_CLOCK);
        Ok(())
    }
}

#[test]
fn only_qualified_private_bootstrap_returns_a_clock() {
    for fail in [
        "none", "get", "set", "missing", "stat", "regular", "device", "entropy", "write", "close",
    ] {
        let closed = Cell::new(0);
        let mut data = Vec::new();
        let endpoint = Fake {
            fail,
            flags: FdFlags::empty(),
            closed: &closed,
            data: &mut data,
        };
        let result = send(endpoint, || {
            ensure!(fail != "entropy", ERR_CLOCK);
            Clock::new_platform(Instant::now(), 10_000, &[9; 48][..], KIND)
        });
        assert_eq!(result.is_ok(), fail == "none", "{fail}");
        assert_eq!(closed.get(), 1);
        if matches!(fail, "none" | "close") {
            assert_eq!(data,format!("{{\"version\":2,\"domain\":\"mono-{}\",\"key\":\"{}\",\"clock\":\"{KIND}\"}}\n","09".repeat(16),"09".repeat(32)).as_bytes());
        } else {
            assert!(data.is_empty());
        }
    }
}

#[test]
fn real_local_transports_and_regular_file_rejection() {
    use std::os::unix::net::UnixStream;
    fn roundtrip(mut read: impl Read, writer: OwnedFd) {
        let clock = send(writer, || new(&[7; 48][..])).unwrap();
        let mut data = Vec::new();
        read.read_to_end(&mut data).unwrap();
        let mut expected = serde_json::to_vec(&clock.bootstrap()).unwrap();
        expected.push(b'\n');
        assert_eq!(data, expected);
    }
    let (read, write) = std::io::pipe().unwrap();
    roundtrip(read, write.into());
    let (read, write) = UnixStream::pair().unwrap();
    roundtrip(read, write.into());
    let file = tempfile::tempfile().unwrap();
    let writer = file.try_clone().unwrap();
    assert!(
        send(OwnedFd::from(writer), || panic!(
            "wrong descriptor consumed entropy"
        ))
        .is_err()
    );
    assert_eq!(file.metadata().unwrap().len(), 0);
}

#[test]
fn admission_never_consumes_an_unrelated_descriptor() {
    let (reader, _) = std::io::pipe().unwrap();
    let mut other = Some(rustix::io::fcntl_dupfd_cloexec(reader, 10).unwrap());
    assert!(bootstrap_inherited(&mut other, &[7; 48][..]).is_err());
    assert!(other.is_some());
    assert!(close_inherited_executable(&mut other).is_err());
    assert!(other.is_some());
}

impl AsRawFd for Fake<'_> {
    fn as_raw_fd(&self) -> i32 {
        4
    }
}

#[test]
fn failed_executable_close_is_never_retried() {
    let calls = Cell::new(0);
    let mut data = Vec::new();
    let mut slot = Some(Fake {
        fail: "close",
        flags: FdFlags::empty(),
        closed: &calls,
        data: &mut data,
    });
    assert!(take(&mut slot, 3).is_err());
    assert!(slot.is_some());
    assert!(close_executable(&mut slot).is_err());
    assert!(close_executable(&mut slot).is_err());
    assert_eq!(calls.get(), usize::from(cfg!(target_os = "linux")));
    assert_eq!(slot.is_none(), cfg!(target_os = "linux"));
}
