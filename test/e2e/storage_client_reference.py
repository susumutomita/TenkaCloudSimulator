"""Cloud Storage operations that were added for the official clients.

The historical inventories name every earlier operation. Projection removes
only the ones named here, so that those inventories keep their meaning.
"""
GCP = '/_simulator/providers/gcp/'
OBJECT = GCP + 'storage/v1/b/{BucketName}/o/{ObjectName}'
DESTINATION = '/b/{DestinationBucket}/o/{DestinationObject}'
UPLOAD = GCP + 'upload/storage/v1/b/{BucketName}/o'
OPERATIONS = {
    (OBJECT, 'patch'): 'GCPPatchObject',
    (OBJECT + '/copyTo' + DESTINATION, 'post'): 'GCPCopyObject',
    (OBJECT + '/rewriteTo' + DESTINATION, 'post'): 'GCPRewriteObject',
    (UPLOAD, 'put'): 'GCPUploadObjectPart',
    (UPLOAD, 'delete'): 'GCPCancelResumableUpload',
}


def project_before_storage_clients(paths):
    """Remove the added operations from a caller-owned copy of the paths."""
    for (path, method), name in OPERATIONS.items():
        operation = paths[path].pop(method)
        assert operation['operationId'] == name, 'Cloud Storage reference changed at ' + path
        if set(paths[path]) <= {'parameters'}:
            del paths[path]
