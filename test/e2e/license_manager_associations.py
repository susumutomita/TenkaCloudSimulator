"""Drive AWS License Manager associations through the real binary with boto3.

Creates license configurations, associates synthetic EC2 instances and an AMI,
reaches an enforced license limit, pages the association lists, restarts the
process and checks that consumption, associations and refusals are unchanged,
then disassociates and deletes everything. No AWS account or network.
"""
import re
import tempfile

from aws_catalog import Team, refused
from aws_catalog_console import expect_record
from scalar_reference import Reference

REGION = 'us-east-1'


def instance(n):
    return f'arn:aws:ec2:{REGION}:000000000000:instance/i-{n:017x}'


def image(n):
    return f'arn:aws:ec2:{REGION}::image/ami-{n:017x}'


def spec(arn, **extra):
    return [{'LicenseConfigurationArn': arn, **extra}]


def every(sdk, method, member, **kwargs):
    items, token, pages = [], None, 0
    while True:
        page = getattr(sdk, method)(MaxResults=2, **({'NextToken': token} if token else {}), **kwargs)
        items += page[member]
        pages += 1
        token = page.get('NextToken')
        if not token:
            return items, pages


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('license-manager')
            hard = sdk.create_license_configuration(Name='windows-server', LicenseCountingType='Instance',
                                                   LicenseCount=3, LicenseCountHardLimit=True)['LicenseConfigurationArn']
            soft = sdk.create_license_configuration(Name='sql-server', LicenseCountingType='Instance',
                                                   LicenseCount=1)['LicenseConfigurationArn']
            vcpu = sdk.create_license_configuration(Name='oracle', LicenseCountingType='vCPU')['LicenseConfigurationArn']
            for n in (1, 2, 3):
                sdk.update_license_specifications_for_resource(ResourceArn=instance(n), AddLicenseSpecifications=spec(hard) + spec(soft))
            sdk.update_license_specifications_for_resource(ResourceArn=image(1), AddLicenseSpecifications=spec(hard, AmiAssociationScope='cross-account') + spec(vcpu))
            refused('LicenseUsageException', lambda: sdk.update_license_specifications_for_resource(
                ResourceArn=instance(4), AddLicenseSpecifications=spec(hard)), 400)
            refused('InvalidParameterValueException', lambda: sdk.update_license_specifications_for_resource(
                ResourceArn=instance(4), AddLicenseSpecifications=spec(vcpu)), 400)
            refused('InvalidParameterValueException', lambda: sdk.delete_license_configuration(LicenseConfigurationArn=hard), 400)
            refused('UnknownOperationException', lambda: sdk.list_failures_for_license_configuration_operations(LicenseConfigurationArn=hard), 501)

            def check():
                got = sdk.get_license_configuration(LicenseConfigurationArn=hard)
                assert got['ConsumedLicenses'] == 3, got
                assert got['ConsumedLicenseSummaryList'] == [{'ResourceType': 'EC2_INSTANCE', 'ConsumedLicenses': 3}], got
                assert got['ManagedResourceSummaryList'] == [{'ResourceType': 'EC2_AMI', 'AssociationCount': 1},
                                                             {'ResourceType': 'EC2_INSTANCE', 'AssociationCount': 3}], got
                assert sdk.get_license_configuration(LicenseConfigurationArn=soft)['ConsumedLicenses'] == 3
                associations, pages = every(sdk, 'list_associations_for_license_configuration', 'LicenseConfigurationAssociations', LicenseConfigurationArn=hard)
                assert pages == 2 and [a['ResourceArn'] for a in associations] == [instance(1), instance(2), instance(3), image(1)], associations
                assert associations[3]['AmiAssociationScope'] == 'cross-account' and 'ResourceOwnerId' not in associations[3]
                assert all(a['AssociationTime'].year >= 2026 for a in associations)
                usage, _ = every(sdk, 'list_usage_for_license_configuration', 'LicenseConfigurationUsageList', LicenseConfigurationArn=hard)
                assert [u['ResourceArn'] for u in usage] == [instance(1), instance(2), instance(3)] and {u['ConsumedLicenses'] for u in usage} == {1}
                one = sdk.list_usage_for_license_configuration(LicenseConfigurationArn=hard, Filters=[{'Name': 'resourceArn', 'Values': [instance(2)]}])
                assert [u['ResourceArn'] for u in one['LicenseConfigurationUsageList']] == [instance(2)]
                specs, _ = every(sdk, 'list_license_specifications_for_resource', 'LicenseSpecifications', ResourceArn=image(1))
                assert [s['LicenseConfigurationArn'] for s in specs] == [hard, vcpu], specs

            check()
            # The API reference and the console read the same usage.
            with Reference(team) as reference:
                seen = reference.target('license-manager', 'ListUsageForLicenseConfiguration', {'LicenseConfigurationArn': hard})['LicenseConfigurationUsageList']
                assert [(u['ResourceArn'], u['ConsumedLicenses']) for u in seen] == [(instance(n), 1) for n in (1, 2, 3)], seen
                with reference.console('AWS License Manager') as page:
                    page.get_by_role('button', name=re.compile('^License configuration')).click()
                    page.get_by_role('option', name=re.compile('^windows-server')).click()
                    for n in (1, 2, 3):
                        expect_record(page, {'Resource': instance(n), 'Consumed': '1'})
                    expect_record(page, {'Resource': image(1), 'AMI scope': 'cross-account'})
            team.stop()
            team.start()
            sdk = team.client('license-manager')
            check()
            refused('LicenseUsageException', lambda: sdk.update_license_specifications_for_resource(
                ResourceArn=instance(4), AddLicenseSpecifications=spec(hard)), 400)
            other = team.client('license-manager', region='ap-northeast-1')
            assert other.list_license_configurations()['LicenseConfigurations'] == []
            assert other.list_license_specifications_for_resource(ResourceArn=instance(1))['LicenseSpecifications'] == []

            # A removal and an addition in one request: instance 1 frees its
            # license and instance 4 takes it.
            sdk.update_license_specifications_for_resource(ResourceArn=instance(1), RemoveLicenseSpecifications=spec(hard))
            sdk.update_license_specifications_for_resource(ResourceArn=instance(4), AddLicenseSpecifications=spec(hard))
            for n in (2, 3, 4):
                sdk.update_license_specifications_for_resource(ResourceArn=instance(n), RemoveLicenseSpecifications=spec(hard))
            for n in (1, 2, 3):
                sdk.update_license_specifications_for_resource(ResourceArn=instance(n), RemoveLicenseSpecifications=spec(soft))
            sdk.update_license_specifications_for_resource(ResourceArn=image(1), RemoveLicenseSpecifications=spec(hard) + spec(vcpu))
            for arn in (hard, soft, vcpu):
                assert sdk.get_license_configuration(LicenseConfigurationArn=arn)['ConsumedLicenses'] == 0
                sdk.delete_license_configuration(LicenseConfigurationArn=arn)
            assert sdk.list_license_configurations()['LicenseConfigurations'] == []
        finally:
            team.stop()
    print('License configurations, synthetic instance and AMI associations, an enforced hard limit, paged association, usage and '
          'specification lists, restart persistence, Region isolation and cleanup passed.')


if __name__ == '__main__':
    main()
