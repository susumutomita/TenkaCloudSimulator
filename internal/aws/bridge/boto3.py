"""Bounded local SDK seam; no credentials, sockets or arbitrary endpoints."""
import base64
import io
import json
from _simulator_bridge import call
from botocore.exceptions import ClientError

_OPERATIONS = {
    'ssm': {'get_parameter': 'GetParameter', 'get_parameters': 'GetParameters'},
    's3': {
        'get_object': 'GetObject', 'put_object': 'PutObject', 'delete_object': 'DeleteObject',
        'list_objects_v2': 'ListObjectsV2', 'delete_objects': 'DeleteObjects',
    },
}

def _list(send, parameters):
    """Joins the answers that fit one exchange to the page that was asked for."""
    from datetime import datetime
    page, limit = send(parameters), parameters.get('MaxKeys', 1000)
    while page['IsTruncated'] and page['KeyCount'] < limit:
        more = send({**parameters, 'MaxKeys': limit - page['KeyCount'], 'ContinuationToken': page.pop('NextContinuationToken')})
        for name in ('Contents', 'CommonPrefixes'):
            if name in more:
                page[name] = page.get(name, []) + more[name]
        page['KeyCount'] += more['KeyCount']
        page['IsTruncated'] = more['IsTruncated']
        if 'NextContinuationToken' in more:
            page['NextContinuationToken'] = more['NextContinuationToken']
    page['MaxKeys'] = limit
    for item in page.get('Contents', []):
        item['LastModified'] = datetime.fromisoformat(item['LastModified'])
    return page

def _delete(send, parameters):
    """Deletes in groups whose names fit one exchange. S3 decides key by key too."""
    delete = parameters.get('Delete') or {}
    objects = delete.get('Objects') or []
    if len(objects) > 1000:
        raise ClientError({'Error': {'Code': 'MalformedXML', 'Message': 'Delete needs 1–1000 Object elements.'}, 'ResponseMetadata': {'HTTPStatusCode': 400}}, 'DeleteObjects')
    groups, size = [[]], 0
    for item in objects:
        length = len(json.dumps(item))
        if groups[-1] and (len(groups[-1]) == 100 or size + length > 32768):
            groups.append([])
            size = 0
        groups[-1].append(item)
        size += length
    result = {}
    for group in groups:
        answer = send({**parameters, 'Delete': {**delete, 'Objects': group}})
        for name in ('Deleted', 'Errors'):
            if name in answer:
                result[name] = result.get(name, []) + answer[name]
        result['ResponseMetadata'] = answer['ResponseMetadata']
    return result

class _Client:
    def __init__(self, service, region):
        self._service, self._region = service, region
    def __getattr__(self, name):
        operation = _OPERATIONS[self._service].get(name)
        if operation is None:
            raise NotImplementedError('This local SDK operation is unavailable')
        def send(parameters):
            request = {'service': self._service, 'operation': operation, 'parameters': parameters}
            if self._region is not None:
                request['region'] = self._region
            response = call(request)
            if 'error' in response:
                error = response['error']
                raise ClientError({'Error': {'Code': error['code'], 'Message': error['message']}, 'ResponseMetadata': {'HTTPStatusCode': error.get('status', 500)}}, operation)
            return response['result']
        def invoke(**parameters):
            if operation == 'ListObjectsV2':
                return _list(send, parameters)
            if operation == 'DeleteObjects':
                return _delete(send, parameters)
            if operation == 'PutObject' and 'Body' in parameters:
                body = parameters['Body']
                if isinstance(body, str):
                    body = body.encode('utf-8')
                if not isinstance(body, bytes):
                    raise TypeError('Body must be bytes or a string')
                if len(body) > 32768:
                    raise ValueError('Local SDK object bodies support at most 32 KiB')
                parameters['Body'] = base64.b64encode(body).decode('ascii')
            result = send(parameters)
            if operation == 'GetObject':
                result['Body'] = io.BytesIO(base64.b64decode(result['Body']))
            return result
        return invoke

def client(service_name, region_name=None, **kwargs):
    if kwargs or service_name not in _OPERATIONS:
        raise NotImplementedError('Only local SSM/S3 clients without endpoints or credentials are supported')
    return _Client(service_name, region_name)
