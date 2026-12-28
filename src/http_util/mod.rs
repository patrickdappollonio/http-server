//! HTTP middleware and static file serving primitives.

mod etag;
mod filter;
mod gzip;
mod range;

pub use etag::{
    PreconditionOutcome, compute_strong_etag, compute_strong_etag_within_limit,
    etag_strong_matches, etag_weak_matches, evaluate_if_range, evaluate_preconditions,
    outer_etag_matches,
};
pub use filter::{
    DEFAULT_CONFIG_FILE_PREFIX, FileFilter, PathResolveError, ResolvedPath,
    is_contained_regular_file, is_hardlinked_to_hidden_in_root, resolve_contained_path,
    resolve_contained_path_bytes_with_filter, resolve_contained_path_with_filter,
};
pub use gzip::{
    DEFAULT_GZIP_MIN_SIZE, accepts_gzip, gzip_compress, is_compressible_content_type,
    should_gzip_response,
};
pub use range::{
    ByteRange, MAX_BYTE_RANGES, RangeResult, format_content_range,
    format_unsatisfiable_content_range, generate_multipart_boundary, multipart_boundary_from_seed,
    multipart_closing_boundary, multipart_content_length, multipart_content_type,
    multipart_part_header, parse_ranges,
};
