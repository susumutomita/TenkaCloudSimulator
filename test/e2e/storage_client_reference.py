"""What the Cloud Storage and S3 references gained for the official clients.

The historical inventories and digests describe the reference before that.
Projection checks exactly these additions and removes them from a copy.
"""
import hashlib
import json

GCP = '/_simulator/providers/gcp/'
OBJECTS = GCP + 'storage/v1/b/{BucketName}/o'
OBJECT = OBJECTS + '/{ObjectName}'
DOWNLOAD = GCP + 'download/storage/v1/b/{BucketName}/o/{ObjectName}'
DESTINATION = '/b/{DestinationBucket}/o/{DestinationObject}'
UPLOAD = GCP + 'upload/storage/v1/b/{BucketName}/o'
OPERATIONS = {
    (OBJECT, 'patch'): 'GCPPatchObject',
    (OBJECT + '/copyTo' + DESTINATION, 'post'): 'GCPCopyObject',
    (OBJECT + '/rewriteTo' + DESTINATION, 'post'): 'GCPRewriteObject',
    (UPLOAD, 'put'): 'GCPUploadObjectPart',
    (UPLOAD, 'delete'): 'GCPCancelResumableUpload',
}
# Parameters, responses and members of the object that earlier operations gained.
GAINED = {
    (OBJECT, 'get'): (('ifMetagenerationMatch', 'Range', 'fields'), ('206', '416'), ('metageneration', 'metadata')),
    (OBJECT, 'delete'): (('ifMetagenerationMatch',), (), ()),
    (OBJECTS, 'get'): (('versions', 'fields'), (), ()),
    (DOWNLOAD, 'get'): (('ifMetagenerationMatch', 'Range'), ('206', '416'), ()),
    (UPLOAD, 'post'): (('ifMetagenerationMatch',), ('413',), ('metageneration', 'metadata')),
}
BYTES = ('Use alt=media for original bytes, whole or as one byte range (Range: bytes=0-99);',
         'Use alt=media for original bytes;')
# The end of a description, now and before.
TEXTS = {
    (OBJECT, 'get'): (BYTES,),
    (DOWNLOAD, 'get'): (BYTES, ('requires alt=media.', 'requires alt=media. Range/resumable transfers remain unsupported.')),
    (UPLOAD, 'post'): (
        ('bounded multipart and resumable are also supported.', 'bounded multipart is also supported.'),
        ('uploadType=resumable takes JSON metadata or no body and answers with the URL of the upload in Location: '
         'send the content there with PUT, whole or in parts.', 'Resumable uploads are unsupported.')),
}
TAG = 'google-cloud-storage and google-api-python-client work with their default settings.'
DELETE_OBJECTS_SHA256 = 'd34f55889f95d2bc80a0f02ed0d2f565d0b997a4db812fcaa9ea163dd6c92195'
ADDITIONS_SHA256 = '2ce178e71251884289def2ccff9e8d489b179573d6109585c7cb533ea2561c51'


def project_before_storage_clients(spec):
    """Check and remove the additions from a caller-owned copy of the reference."""
    paths, added = spec['paths'], []
    # DeleteObjects is the only later addition to the native S3 routes.
    deletion = paths['/{bucket}'].pop('post', None)
    digest = hashlib.sha256(json.dumps(deletion, sort_keys=True).encode()).hexdigest()
    assert digest == DELETE_OBJECTS_SHA256, 'S3 DeleteObjects reference changed: ' + digest
    for (path, method), name in OPERATIONS.items():
        operation = paths[path].pop(method)
        assert operation['operationId'] == name, 'Cloud Storage reference changed at ' + path
        added.append(operation)
        if set(paths[path]) <= {'parameters'}:
            added.append(paths.pop(path))
    for (path, method), (parameters, responses, members) in GAINED.items():
        operation = paths[path][method]
        added.append([item for item in operation['parameters'] if item.get('name') in parameters])
        operation['parameters'] = [item for item in operation['parameters'] if item.get('name') not in parameters]
        added.append([operation['responses'].pop(status) for status in responses])
        if members:
            properties = operation['responses']['200']['content']['application/json']['schema']['properties']
            added.append([properties.pop(member) for member in members])
    for (path, method), changes in TEXTS.items():
        for now, before in changes:
            text = paths[path][method]['description']
            assert text.count(now) == 1, 'Cloud Storage description changed at ' + path
            paths[path][method]['description'] = text.replace(now, before)
    tag = next(entry for entry in spec['tags'] if entry['name'] == 'Google Cloud Storage')
    tag['description'], found, text = tag['description'].partition(TAG)
    added.append(found + text)
    digest = hashlib.sha256(json.dumps(added, sort_keys=True).encode()).hexdigest()
    assert digest == ADDITIONS_SHA256, 'Cloud Storage reference changed: ' + digest
