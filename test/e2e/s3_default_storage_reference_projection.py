"""Preserve the exact reviewed S3 default-storage-class delta from PR #719."""

import json
from pathlib import Path

_DELTA = Path(__file__).with_name("s3_default_storage_reference_delta.json")


def project_before_s3_default_storage_class(spec, digest):
    """Validate every changed field before restoring the older reference shape."""
    changes = json.loads(_DELTA.read_text(encoding="utf-8"))
    pending = []
    for path, accepted_sha, had_prior, prior in changes:
        parent = spec
        key = path[-1]
        try:
            for segment in path[:-1]:
                parent = parent[segment]
            actual = parent[key]
        except (KeyError, IndexError):
            raise AssertionError(f"S3 default storage class field missing: {path}") from None
        assert digest(actual) == accepted_sha, f"S3 default storage class field changed: {path}"
        pending.append((parent, key, had_prior, prior))

    for parent, key, had_prior, prior in pending:
        if had_prior:
            parent[key] = prior
        else:
            del parent[key]
