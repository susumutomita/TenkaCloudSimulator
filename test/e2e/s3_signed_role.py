"""Change the public access block of a bucket and read an object with a role session, as the AWS CLI does.

The SDK has no access token of the simulator: its signature is all that
identifies it. The role reaches the bucket of its policy with three operations.
Another bucket, any other operation, another team and a deleted role are refused.
"""
import json
import tempfile

from botocore.config import Config

from aws_catalog import Team, refused

OPEN = {'BlockPublicAcls': True, 'IgnorePublicAcls': True, 'BlockPublicPolicy': False, 'RestrictPublicBuckets': False}
KEYS = ('reports/latest.txt', 'day=2026-12-24/a b+c.txt', '日本語.txt')


def signed(team, service, key, secret, session=None):
    return team.sdk.client(service, endpoint_url=team.endpoint, region_name='us-east-1', aws_access_key_id=key, aws_secret_access_key=secret,
                           aws_session_token=session, config=Config(retries={'max_attempts': 0}))


def assume(team, role, statements):
    iam = signed(team, 'iam', 'TCSIMOPERATOR', team.token)
    trust = {'Version': '2012-10-17', 'Statement': {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'AWS': 'arn:aws:iam::999999999999:root'}}}
    arn = iam.create_role(RoleName=role, AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']
    iam.put_role_policy(RoleName=role, PolicyName='bucket', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': statements}))
    session = signed(team, 'sts', 'TCSIMOPERATOR', team.token).assume_role(RoleArn=arn, RoleSessionName='drill')['Credentials']
    return session['AccessKeyId'], session['SecretAccessKey'], session['SessionToken']


def check(team, player):
    """The role changes and reads its own bucket, and learns nothing about another one."""
    player.put_public_access_block(Bucket='records', PublicAccessBlockConfiguration=OPEN)
    assert player.get_public_access_block(Bucket='records')['PublicAccessBlockConfiguration'] == OPEN
    for key in KEYS:
        assert player.get_object(Bucket='records', Key=key)['Body'].read() == key.encode()
    refused('NoSuchKey', lambda: player.get_object(Bucket='records', Key='absent'), 404)
    for bucket in ('private', 'absent'):
        refused('AccessDenied', lambda: player.get_public_access_block(Bucket=bucket), 403)
        refused('AccessDenied', lambda: player.put_public_access_block(Bucket=bucket, PublicAccessBlockConfiguration=OPEN), 403)
        refused('AccessDenied', lambda: player.get_object(Bucket=bucket, Key=KEYS[0]), 403)
    # The policy allows every S3 action on the bucket: these are refused because the simulator does not serve them to a signature.
    for call in (lambda: player.put_object(Bucket='records', Key='new', Body=b'x'), lambda: player.delete_public_access_block(Bucket='records'),
                 lambda: player.list_objects_v2(Bucket='records'), lambda: player.get_object(Bucket='records', Key=KEYS[0], VersionId='null')):
        refused('NotImplemented', call, 501)


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            storage = team.client('s3')
            for bucket in ('records', 'private'):
                storage.create_bucket(Bucket=bucket)
            for key in KEYS:
                storage.put_object(Bucket='records', Key=key, Body=key.encode())
            storage.put_object(Bucket='private', Key=KEYS[0], Body=b'private')
            before = storage.get_public_access_block(Bucket='private')['PublicAccessBlockConfiguration']
            access = assume(team, 'player', [{'Effect': 'Allow', 'Action': 's3:*', 'Resource': ['arn:aws:s3:::records', 'arn:aws:s3:::records/*']}])
            player = signed(team, 's3', *access)
            check(team, player)
            reader = signed(team, 's3', *assume(team, 'reader', [{'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::records/reports/*'}]))
            assert reader.get_object(Bucket='records', Key=KEYS[0])['Body'].read() == KEYS[0].encode()
            refused('AccessDenied', lambda: reader.get_object(Bucket='records', Key=KEYS[2]), 403)
            refused('AccessDenied', lambda: reader.get_public_access_block(Bucket='records'), 403)
            # As in AWS, only a role that may list the bucket learns that a key is absent.
            refused('AccessDenied', lambda: reader.get_object(Bucket='records', Key='reports/absent'), 403)

            refused('SignatureDoesNotMatch', lambda: signed(team, 's3', access[0], '0' * 64, access[2]).get_object(Bucket='records', Key=KEYS[0]), 403)
            refused('InvalidAccessKeyId', lambda: signed(other, 's3', *access).get_object(Bucket='records', Key=KEYS[0]), 403)
            iam = team.client('iam')
            iam.delete_role_policy(RoleName='player', PolicyName='bucket')
            refused('AccessDenied', lambda: player.get_object(Bucket='records', Key=KEYS[0]), 403)
            iam.delete_role(RoleName='player')
            refused('InvalidAccessKeyId', lambda: player.get_object(Bucket='records', Key=KEYS[0]), 403)

            # The same store that the operator and the console use holds the change, also after a restart.
            for _ in range(2):
                assert storage.get_public_access_block(Bucket='records')['PublicAccessBlockConfiguration'] == OPEN
                assert storage.get_public_access_block(Bucket='private')['PublicAccessBlockConfiguration'] == before
                team.stop()
                team.start()
                storage = team.client('s3')
            refused('InvalidAccessKeyId', lambda: reader.get_object(Bucket='records', Key=KEYS[0]), 403)
        finally:
            other.stop()
            team.stop()
    print('Signed S3 role: public access block, object reads, another bucket, other operations, another team, deleted role and restart passed.')


if __name__ == '__main__':
    main()
