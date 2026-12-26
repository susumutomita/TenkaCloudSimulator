"""Drive an Amazon MQ broker lifecycle through boto3 against the built binary.

Run by hand (no CI step runs it): the fixture in catalog_fixtures/mq.json is the
CI-run lifecycle. This script adds a restart in the middle of a pending update,
checks that a participant is refused before any change, and that passwords are
never returned. It needs dist/tenkacloud-simulator and the pinned boto3.
"""
import base64
import secrets
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team

PASSWORD = secrets.token_urlsafe(16)
XML = base64.b64encode(b'<broker xmlns="http://activemq.apache.org/schema/core"><destinationPolicy/></broker>').decode()


def wait_for(mq, broker, state):
    expires = time.monotonic() + 30
    while True:
        described = mq.describe_broker(BrokerId=broker)
        if described['BrokerState'] == state:
            return described
        assert time.monotonic() < expires, (state, described['BrokerState'])
        time.sleep(0.25)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            mq = team.client('mq')
            cfg = mq.create_configuration(Name='lifecycle', EngineType='ACTIVEMQ', EngineVersion='5.17.6')
            mq.update_configuration(ConfigurationId=cfg['Id'], Data=XML, Description='tuned')
            params = dict(BrokerName='lifecycle', EngineType='ACTIVEMQ', EngineVersion='5.17.6',
                HostInstanceType='mq.t3.micro', DeploymentMode='SINGLE_INSTANCE', PubliclyAccessible=False,
                SubnetIds=['subnet-0123456789abcdef0'], Configuration={'Id': cfg['Id'], 'Revision': 2},
                Users=[{'Username': 'admin1', 'Password': PASSWORD}])
            try:
                mq.create_broker(**dict(params, EngineVersion='5.18.invalid'))
                raise AssertionError('a malformed broker version was accepted')
            except ClientError as error:
                assert error.response['Error']['Code'] == 'BadRequestException'
            created = mq.create_broker(**params)
            broker = created['BrokerId']
            assert 'BrokerInstances' not in mq.describe_broker(BrokerId=broker), 'no endpoint is served'
            try:
                mq.update_broker(BrokerId=broker, EngineVersion='5.17.10')
                raise AssertionError('a broker still being created accepted an update')
            except ClientError as error:
                assert error.response['Error']['Code'] == 'ConflictException'
            wait_for(mq, broker, 'RUNNING')
            mq.update_broker(BrokerId=broker, EngineVersion='5.17.10')
            for target in ('5.17.5', '5.9', '5.18.1.0', '5.18'):
                try:
                    mq.update_broker(BrokerId=broker, EngineVersion=target, AutoMinorVersionUpgrade=False, HostInstanceType='mq.m5.large')
                    raise AssertionError(f'invalid broker update accepted for {target}')
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'BadRequestException'
            team.stop()
            team.start()
            mq = team.client('mq')
            described = mq.describe_broker(BrokerId=broker)
            assert described['EngineVersion'] == '5.17.6' and described['PendingEngineVersion'] == '5.17.10', described
            assert described['AutoMinorVersionUpgrade'] and 'PendingHostInstanceType' not in described
            raw = []
            mq.meta.events.register('before-parse.mq.DescribeUser', lambda response_dict, **kw: raw.append(response_dict['body']))
            mq.describe_user(BrokerId=broker, Username='admin1')
            assert raw and b'admin1' in raw[0], 'the raw DescribeUser body was not captured'
            assert PASSWORD.encode() not in raw[0] and b'assword' not in raw[0], raw[0]
            mq.reboot_broker(BrokerId=broker)
            assert wait_for(mq, broker, 'RUNNING')['EngineVersion'] == '5.17.10'
            mq.update_broker(BrokerId=broker, EngineVersion='5.18')
            mq.reboot_broker(BrokerId=broker)
            upgraded = wait_for(mq, broker, 'RUNNING')
            assert upgraded['EngineVersion'] == '5.18' and 'PendingEngineVersion' not in upgraded
            mq.delete_broker(BrokerId=broker)
            expires = time.monotonic() + 30
            while mq.list_brokers()['BrokerSummaries']:
                assert time.monotonic() < expires, 'deletion did not complete'
                time.sleep(0.25)
            mq.delete_configuration(ConfigurationId=cfg['Id'])
            print('Amazon MQ broker lifecycle passed')
        finally:
            team.stop()


if __name__ == '__main__':
    main()
