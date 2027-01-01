//! App Engine: a part of the Admin API v1, and the local address of the
//! deployed applications, which run as Python 3.12 WSGI applications in the
//! contained CPython.
pub mod internal;
mod serve;
mod store;
mod target;
