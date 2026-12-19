"""Drive AWS IoT Core certificates, policy attachments and thing principals with boto3, across a restart."""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def code(call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        return error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
    raise AssertionError('expected a refusal')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            iot = team.client('iot')
            iot.create_thing(thingName='sensor-1')
            iot.create_policy(policyName='sensor-connect', policyDocument='{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iot:Connect","Resource":"*"}]}')
            created = iot.create_keys_and_certificate(setAsActive=True)
            cert_id, cert_arn = created['certificateId'], created['certificateArn']
            assert created['keyPair']['PrivateKey'].startswith('-----BEGIN RSA PRIVATE KEY-----')
            assert created['certificatePem'].startswith('-----BEGIN CERTIFICATE-----')
            iot.attach_policy(policyName='sensor-connect', target=cert_arn)
            iot.attach_thing_principal(thingName='sensor-1', principal=cert_arn, thingPrincipalType='EXCLUSIVE_THING')
            iot.create_thing(thingName='sensor-2')
            assert code(iot.attach_thing_principal, thingName='sensor-2', principal=cert_arn) == ('InvalidRequestException', 400)
            assert code(iot.delete_policy, policyName='sensor-connect') == ('DeleteConflictException', 409)
            assert code(iot.delete_certificate, certificateId=cert_id) == ('CertificateStateException', 406)

            team.stop()
            team.start()
            iot = team.client('iot')
            described = iot.describe_certificate(certificateId=cert_id)['certificateDescription']
            assert described['status'] == 'ACTIVE' and described['certificateMode'] == 'DEFAULT'
            assert described['creationDate'].year >= 2026 and described['validity']['notAfter'].year == 2049
            assert [p['policyName'] for p in iot.list_attached_policies(target=cert_arn)['policies']] == ['sensor-connect']
            assert iot.list_targets_for_policy(policyName='sensor-connect')['targets'] == [cert_arn]
            assert iot.list_thing_principals(thingName='sensor-1')['principals'] == [cert_arn]
            assert iot.list_principal_things(principal=cert_arn)['things'] == ['sensor-1']
            assert [c['certificateId'] for c in iot.list_certificates()['certificates']] == [cert_id]
            assert team.client('iot', region='ap-northeast-1').list_certificates()['certificates'] == []

            iot.update_certificate(certificateId=cert_id, newStatus='INACTIVE')
            assert code(iot.delete_certificate, certificateId=cert_id, forceDelete=True) == ('DeleteConflictException', 409)
            iot.detach_thing_principal(thingName='sensor-1', principal=cert_arn)
            iot.delete_certificate(certificateId=cert_id, forceDelete=True)
            assert code(iot.describe_certificate, certificateId=cert_id) == ('ResourceNotFoundException', 404)
            assert iot.list_targets_for_policy(policyName='sensor-connect')['targets'] == []
            iot.delete_policy(policyName='sensor-connect')
            iot.delete_thing(thingName='sensor-1')
            iot.delete_thing(thingName='sensor-2')
            assert iot.list_certificates()['certificates'] == [] and iot.list_things()['things'] == []
        finally:
            team.stop()
    print('AWS IoT certificate creation, policy and thing attachment, refusals, restart readback and cleanup passed.')


if __name__ == '__main__':
    main()
