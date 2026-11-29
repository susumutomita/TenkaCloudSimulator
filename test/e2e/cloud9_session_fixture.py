"""Create the native STS identity used by the Cloud9 catalog fixture."""
from contextlib import ExitStack
import json

from botocore.config import Config

ROLE = 'CatalogCloud9Member'


def local_client(stack, team, service, credentials=None):
    credentials = credentials or {'aws_access_key_id': 'TCSIMOPERATOR', 'aws_secret_access_key': team.token}
    client = team.sdk.client(
        service, region_name='us-east-1', endpoint_url=team.endpoint,
        config=Config(retries={'max_attempts': 0}, connect_timeout=2, read_timeout=5),
        **credentials)
    stack.callback(client.close)
    return client


def issue_cloud9_identities(team):
    trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow',
             'Principal': {'AWS': 'arn:aws:iam::999999999999:root'}, 'Action': 'sts:AssumeRole'}]}
    with ExitStack() as stack:
        iam = local_client(stack, team, 'iam')
        role = None
        try:
            role = iam.create_role(RoleName=ROLE, AssumeRolePolicyDocument=json.dumps(trust))['Role']
            sts = local_client(stack, team, 'sts')
            result = {}
            for name in ('owner', 'collaborator'):
                issued = sts.assume_role(RoleArn=role['Arn'], RoleSessionName=name)
                credentials = issued['Credentials']
                signed = local_client(stack, team, 'sts', {
                    'aws_access_key_id': credentials['AccessKeyId'],
                    'aws_secret_access_key': credentials['SecretAccessKey'],
                    'aws_session_token': credentials['SessionToken'],
                })
                identity = signed.get_caller_identity()
                assert identity['UserId'] == issued['AssumedRoleUser']['AssumedRoleId'] == role['RoleId']+':'+name
                assert identity['Arn'] == issued['AssumedRoleUser']['Arn']
                result[name+'Arn'], result[name+'ID'] = identity['Arn'], identity['UserId']
            return result
        except BaseException:
            if role:
                iam.delete_role(RoleName=ROLE)
            raise


def cleanup_cloud9_role(team):
    with ExitStack() as stack:
        local_client(stack, team, 'iam').delete_role(RoleName=ROLE)
