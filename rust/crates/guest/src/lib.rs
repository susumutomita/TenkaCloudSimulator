pub const COMPONENT: &str = "guest";

#[cfg(unix)]
pub mod battle;
#[cfg(unix)]
pub mod bundle;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod probe;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod probeclock;
#[cfg(unix)]
pub mod qga;
#[cfg(unix)]
pub mod vm;
