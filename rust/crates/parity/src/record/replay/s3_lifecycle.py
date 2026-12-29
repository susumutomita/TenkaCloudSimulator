"""S2-02 SDK round trip across a restart. Keep open parts in the first snapshot."""
from contextlib import closing, contextmanager
import json
import os
from pathlib import Path
import sys
import tempfile

import boto3
import botocore
from botocore.exceptions import ClientError

sys.path.insert(0, str(Path("test/e2e").resolve()))
from s3_default_storage_class import OLDEST, Team


@contextmanager
def running(team, labels):
    def observe(model, http_response, **_):
        labels.append(["s3:" + model.name, http_response.status_code])

    try:
        team.start()
        with closing(team.client()) as client:
            client.meta.events.register("after-call.s3", observe)
            yield client
    finally:
        team.stop()


def refused(status, operation, **args):
    try:
        operation(**args)
    except ClientError as exc:
        assert exc.response["ResponseMetadata"]["HTTPStatusCode"] == status, (
            operation.__name__, exc.response["Error"]["Code"])
    else:
        raise AssertionError(f"Expected refusal from {operation.__name__}")


def run(team, labels):
    bucket = "parity-objects"
    missing = "parity-absent"
    source = dict(Bucket=bucket, Key="source")
    copy = dict(Bucket=bucket, Key="copy")
    target = dict(Bucket=bucket, Key="parts/data")
    tags = {"TagSet": [{"Key": "team", "Value": "local"}]}
    block = {"BlockPublicAcls": True, "BlockPublicPolicy": True,
             "IgnorePublicAcls": True, "RestrictPublicBuckets": True}
    default = {"DefaultStorageClass": "INTELLIGENT_TIERING"}
    delete = {"Objects": [{"Key": "source"}, {"Key": "copy"}, {"Key": target["Key"]}]}
    with running(team, labels) as s3:
        assert not s3.list_buckets()["Buckets"]
        s3.create_bucket(Bucket=bucket)
        refused(409, s3.create_bucket, Bucket=bucket)
        s3.head_bucket(Bucket=bucket)
        assert not s3.get_bucket_location(Bucket=bucket)["LocationConstraint"]
        for operation in (s3.head_bucket, s3.get_bucket_location, s3.get_bucket_versioning,
                          s3.get_bucket_default_storage_class, s3.delete_bucket_tagging,
                          s3.delete_public_access_block, s3.list_objects, s3.list_objects_v2,
                          s3.list_object_versions, s3.list_multipart_uploads):
            refused(404, operation, Bucket=missing)
        refused(404, s3.get_bucket_tagging, Bucket=bucket)
        refused(404, s3.get_public_access_block, Bucket=missing)
        refused(404, s3.put_bucket_tagging, Bucket=missing, Tagging=tags)
        refused(404, s3.put_bucket_versioning, Bucket=missing, VersioningConfiguration={"Status": "Enabled"})
        refused(400, s3.put_bucket_default_storage_class, Bucket=bucket,
                DefaultStorageClassConfiguration={"DefaultStorageClass": "GLACIER"})
        s3.put_bucket_tagging(Bucket=bucket, Tagging=tags)
        s3.put_public_access_block(Bucket=bucket, PublicAccessBlockConfiguration=block)
        s3.put_bucket_default_storage_class(Bucket=bucket, DefaultStorageClassConfiguration=default)
        refused(404, s3.put_object, Bucket=missing, Key="missing", Body=b"data")
        refused(404, s3.delete_object, Bucket=missing, Key="missing")
        refused(404, s3.delete_objects, Bucket=missing, Delete=delete)
        refused(404, s3.copy_object, **copy, CopySource=f"{bucket}/missing")
        refused(404, s3.create_multipart_upload, Bucket=missing, Key="missing")
        s3.put_object(**source, Body=b"copy me", Metadata={"name": "original"})
        s3.copy_object(**copy, CopySource=f"{bucket}/source")
        upload = dict(target, UploadId=s3.create_multipart_upload(**target)["UploadId"])
        part = s3.upload_part(**upload, PartNumber=1, Body=b"saved part")
        refused(409, s3.delete_bucket, Bucket=bucket)
    with running(team, labels) as s3:
        assert s3.get_bucket_tagging(Bucket=bucket)["TagSet"] == tags["TagSet"]
        assert s3.get_public_access_block(Bucket=bucket)["PublicAccessBlockConfiguration"] == block
        assert s3.get_bucket_default_storage_class(Bucket=bucket)["DefaultStorageClassConfiguration"] == default
        assert "Status" not in s3.get_bucket_versioning(Bucket=bucket)
        assert s3.head_object(**copy)["Metadata"] == {"name": "original"}
        # The two list APIs truncate timestamps to seconds. List the retained
        # objects before completion, so a fast restart cannot make a newer
        # object appear older than its nanosecond-resolution uploaded part.
        for listing in (s3.list_objects, s3.list_objects_v2):
            result = listing(Bucket=bucket)
            assert [o["Key"] for o in result["Contents"]] == ["copy", "source"]
        assert result["KeyCount"] == 2
        assert s3.list_multipart_uploads(Bucket=bucket)["Uploads"][0]["UploadId"] == upload["UploadId"]
        assert s3.list_parts(**upload)["Parts"][0]["ETag"] == part["ETag"]
        parts = {"Parts": [{"PartNumber": 1, "ETag": part["ETag"]}]}
        s3.complete_multipart_upload(**upload, MultipartUpload=parts)
        with closing(s3.get_object(**target)["Body"]) as body:
            assert body.read() == b"saved part"
        refused(404, s3.complete_multipart_upload, **upload, MultipartUpload=parts)
        refused(404, s3.list_parts, **upload)
        refused(404, s3.upload_part, **upload, PartNumber=1, Body=b"late")
        refused(404, s3.abort_multipart_upload, **upload)
        retry = s3.create_multipart_upload(**target)
        s3.abort_multipart_upload(**target, UploadId=retry["UploadId"])
        # ListObjectVersions preserves nanoseconds for the just-published key.
        versions = s3.list_object_versions(Bucket=bucket, Prefix="parts/")["Versions"]
        assert [(v["Key"], v["IsLatest"]) for v in versions] == [(target["Key"], True)]
        assert len(s3.delete_objects(Bucket=bucket, Delete=delete)["Deleted"]) == 3
        s3.delete_public_access_block(Bucket=bucket)
        s3.delete_bucket_tagging(Bucket=bucket)
        s3.delete_bucket(Bucket=bucket)


if __name__ == "__main__":
    if not __debug__ or (boto3.__version__, botocore.__version__) != (OLDEST, OLDEST):
        raise RuntimeError("Use test/e2e/requirements-s3-default-storage-class.txt without -O")
    os.environ.update(AWS_CONFIG_FILE=os.devnull, AWS_SHARED_CREDENTIALS_FILE=os.devnull,
                      AWS_EC2_METADATA_DISABLED="true", NO_PROXY="127.0.0.1", no_proxy="127.0.0.1")
    with tempfile.TemporaryDirectory() as folder:
        labels = []
        run(Team(Path(folder) / "team"), labels)
        Path(sys.argv[1]).write_text(json.dumps(labels))
