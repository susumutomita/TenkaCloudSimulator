"""AWS Shield Advanced against the real binary and the pinned boto3.

One team process holds a subscription, protections of resources that exist in
the simulator (a Route 53 hosted zone and a Global Accelerator accelerator),
protection groups whose members are computed from those protections, and the
stored response team settings. The process is restarted in the middle. The
subscription is never deleted: its one-year commitment cannot complete here.
"""
import tempfile

from aws_catalog import Team, refused


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-shield-') as directory:
        team = Team(directory)
        team.start()
        try:
            shield = team.client('shield')
            route53 = team.client('route53')
            accelerator = team.client('globalaccelerator')
            zone = route53.create_hosted_zone(Name='shield.example.com.', CallerReference='shield-1')['HostedZone']['Id']
            zone_arn = 'arn:aws:route53:::hostedzone/' + zone.rsplit('/', 1)[-1]
            accel = accelerator.create_accelerator(Name='edge', Enabled=False)['Accelerator']['AcceleratorArn']
            refused('ResourceNotFoundException', lambda: shield.create_protection(Name='early', ResourceArn=zone_arn), 400)
            shield.create_subscription()
            first = shield.create_protection(Name='zone', ResourceArn=zone_arn)['ProtectionId']
            second = shield.create_protection(Name='edge', ResourceArn=accel)['ProtectionId']
            shield.create_protection_group(ProtectionGroupId='everything', Aggregation='SUM', Pattern='ALL')
            shield.create_protection_group(ProtectionGroupId='zones', Aggregation='MAX', Pattern='BY_RESOURCE_TYPE',
                                           ResourceType='ROUTE_53_HOSTED_ZONE')
            shield.create_protection_group(ProtectionGroupId='picked', Aggregation='MEAN', Pattern='ARBITRARY', Members=[accel, zone_arn])

            def members(group):
                return sorted(shield.list_resources_in_protection_group(ProtectionGroupId=group)['ResourceArns'])
            assert members('everything') == sorted([zone_arn, accel]) and members('zones') == [zone_arn]
            assert members('picked') == sorted([zone_arn, accel])
            shield.delete_protection(ProtectionId=second)
            assert members('everything') == [zone_arn] and members('picked') == [zone_arn]
            accelerator.delete_accelerator(AcceleratorArn=accel)
            refused('InvalidResourceException', lambda: shield.create_protection(Name='edge', ResourceArn=accel), 400)
            refused('ResourceAlreadyExistsException', lambda: shield.create_protection(Name='again', ResourceArn=zone_arn), 400)

            team.stop()
            team.start()
            shield = team.client('shield')
            assert shield.get_subscription_state()['SubscriptionState'] == 'ACTIVE'
            assert shield.describe_protection(ResourceArn=zone_arn)['Protection']['Id'] == first
            assert members('everything') == [zone_arn]
            assert shield.list_attacks()['AttackSummaries'] == []
            statistics = shield.describe_attack_statistics()
            assert [item['AttackCount'] for item in statistics['DataItems']] == [0]
            for group in ('everything', 'zones', 'picked'):
                shield.delete_protection_group(ProtectionGroupId=group)
            shield.delete_protection(ProtectionId=first)
            assert shield.list_protections()['Protections'] == []
            print('AWS Shield lifecycle passed')
        finally:
            team.stop()


if __name__ == '__main__':
    main()
