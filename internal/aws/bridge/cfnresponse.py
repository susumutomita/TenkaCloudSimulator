"""CloudFormation response helper for a host-bound simulator invocation."""
from _simulator_bridge import call

SUCCESS = 'SUCCESS'
FAILED = 'FAILED'


def send(event, context, responseStatus, responseData, physicalResourceId=None,
         noEcho=False, reason=None):
    # A delete acknowledges the physical resource selected by CloudFormation.
    # This also handles providers that omit the optional ID on deletion.
    if physicalResourceId is None:
        if event['RequestType'] == 'Delete':
            physicalResourceId = event['PhysicalResourceId']
        else:
            # Local Lambda has no CloudWatch log stream. Keep an existing
            # physical ID, or use the host's request ID on a first invocation.
            physicalResourceId = getattr(context, 'log_stream_name', None) or (
                event.get('PhysicalResourceId') or event['RequestId'])
    body = {
        'Status': responseStatus,
        'PhysicalResourceId': physicalResourceId,
        'StackId': event['StackId'],
        'RequestId': event['RequestId'],
        'LogicalResourceId': event['LogicalResourceId'],
    }
    if reason is not None:
        body['Reason'] = reason
    elif responseStatus == FAILED:
        body['Reason'] = 'Custom resource provider reported failure.'
    if event['RequestType'] == 'Delete':
        if responseData != {} or noEcho is not False:
            raise ValueError('Delete responses do not support Data or NoEcho')
    else:
        body['Data'] = responseData
        body['NoEcho'] = noEcho
    reply = call({'service': 'cfnresponse', 'operation': 'Send',
                  'responseURL': event['ResponseURL'], 'response': body})
    if 'error' in reply:
        raise RuntimeError(reply['error']['message'])
