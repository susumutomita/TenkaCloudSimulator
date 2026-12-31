pub const COMPONENT: &str = "guest";

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod probe;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod probeclock;
