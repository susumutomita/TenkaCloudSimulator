//! Image settings are exclusive within a single create or update request.
//! An image retained from an earlier request does not participate.
pub fn image_scope(application_image: bool, worker_image: bool) -> Result<(), &'static str> {
    if application_image && worker_image {
        return Err(
            "Specify imageConfiguration for all workers or per worker type, not both in the same request.",
        );
    }
    Ok(())
}
