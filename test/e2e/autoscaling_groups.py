"""Drive Amazon EC2 Auto Scaling groups and scaling policies with boto3 against the built binary.

The simulator launches no instance: a group keeps its sizes, and the one
capacity transition is a change of DesiredCapacity inside MinSize and MaxSize
followed by a cooldown of the engine clock. The script waits for a real two
second cooldown, restarts the process in the middle, checks a participant's
identity policy and the second Region, and cleans up. It is run by hand; no
CI step runs it.
"""
import tempfile
import time

from aws_catalog import Team, refused

GROUP = 'shop-asg'


def group(sdk, name=GROUP):
    [found] = sdk.describe_auto_scaling_groups(AutoScalingGroupNames=[name])['AutoScalingGroups']
    return found


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('autoscaling')
            sdk.create_launch_configuration(LaunchConfigurationName='shop-lc', ImageId='ami-0123456789abcdef0', InstanceType='t3.micro')
            refused('ValidationError', lambda: sdk.create_auto_scaling_group(AutoScalingGroupName=GROUP, LaunchConfigurationName='missing', MinSize=1, MaxSize=5), 400)
            sdk.create_auto_scaling_group(AutoScalingGroupName=GROUP, LaunchConfigurationName='shop-lc', MinSize=1, MaxSize=10, DefaultCooldown=2,
                                          AvailabilityZones=['us-east-1a'], Tags=[{'Key': 'team', 'Value': 'web', 'PropagateAtLaunch': False}])
            created = group(sdk)
            assert created['DesiredCapacity'] == 1 and created['Instances'] == [] and created['DefaultCooldown'] == 2, created
            assert created['AutoScalingGroupARN'].startswith('arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:'), created
            assert created['Tags'] == [{'ResourceId': GROUP, 'ResourceType': 'auto-scaling-group', 'Key': 'team', 'Value': 'web', 'PropagateAtLaunch': False}], created['Tags']
            refused('ResourceInUse', lambda: sdk.delete_launch_configuration(LaunchConfigurationName='shop-lc'), 400)

            out = sdk.put_scaling_policy(AutoScalingGroupName=GROUP, PolicyName='out', AdjustmentType='ChangeInCapacity', ScalingAdjustment=2)
            assert out['Alarms'] == [] and out['PolicyARN'].endswith(f':autoScalingGroupName/{GROUP}:policyName/out'), out
            sdk.put_scaling_policy(AutoScalingGroupName=GROUP, PolicyName='steps', PolicyType='StepScaling', AdjustmentType='PercentChangeInCapacity',
                                   StepAdjustments=[{'MetricIntervalLowerBound': 0, 'MetricIntervalUpperBound': 10, 'ScalingAdjustment': 0},
                                                    {'MetricIntervalLowerBound': 10, 'ScalingAdjustment': 50}])
            refused('ValidationError', lambda: sdk.put_scaling_policy(AutoScalingGroupName=GROUP, PolicyName='track', PolicyType='TargetTrackingScaling',
                TargetTrackingConfiguration={'TargetValue': 50.0, 'PredefinedMetricSpecification': {'PredefinedMetricType': 'ASGAverageCPUUtilization'}}), 400)

            # One bounded transition: 1 -> 4, then the cooldown refuses honoured changes for two seconds.
            sdk.set_desired_capacity(AutoScalingGroupName=GROUP, DesiredCapacity=4, HonorCooldown=True)
            started = time.monotonic()
            refused('ScalingActivityInProgress', lambda: sdk.execute_policy(AutoScalingGroupName=GROUP, PolicyName='out', HonorCooldown=True), 400)
            refused('ValidationError', lambda: sdk.set_desired_capacity(AutoScalingGroupName=GROUP, DesiredCapacity=11), 400)
            assert group(sdk)['DesiredCapacity'] == 4

            team.stop()
            team.start()
            sdk = team.client('autoscaling')
            assert group(sdk)['DesiredCapacity'] == 4
            assert [p['PolicyName'] for p in sdk.describe_policies(AutoScalingGroupName=GROUP)['ScalingPolicies']] == ['out', 'steps']
            time.sleep(max(0.0, 2.2 - (time.monotonic() - started)))
            sdk.execute_policy(AutoScalingGroupName=GROUP, PolicyName='out', HonorCooldown=True)
            assert group(sdk)['DesiredCapacity'] == 6
            # A step policy is chosen by the breach and held at MaxSize: 50 percent of 6 is 3, then 4 would pass 10.
            sdk.execute_policy(PolicyName='steps', MetricValue=75.0, BreachThreshold=50.0)
            assert group(sdk)['DesiredCapacity'] == 9
            sdk.execute_policy(PolicyName=out['PolicyARN'])
            assert group(sdk)['DesiredCapacity'] == 10
            refused('ValidationError', lambda: sdk.execute_policy(PolicyName='steps', MetricValue=40.0, BreachThreshold=50.0), 400)
            # Lowering MaxSize without DesiredCapacity moves the group to the new bound.
            sdk.update_auto_scaling_group(AutoScalingGroupName=GROUP, MaxSize=7)
            assert group(sdk)['DesiredCapacity'] == 7 and group(sdk)['Instances'] == []

            # A participant may scale this group only; the explicit deny wins.
            policy = {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'autoscaling:Describe*', 'Resource': '*'},
                {'Effect': 'Allow', 'Action': ['autoscaling:SetDesiredCapacity', 'autoscaling:ExecutePolicy'], 'Resource': created['AutoScalingGroupARN']}]}
            team.control('PUT', '/_simulator/v1/iam/principals/scaler/policy', policy)
            limited = team.client('autoscaling', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'scaler'})['AccessToken'])
            limited.set_desired_capacity(AutoScalingGroupName=GROUP, DesiredCapacity=3)
            assert group(limited)['DesiredCapacity'] == 3
            refused('AccessDenied', lambda: limited.delete_auto_scaling_group(AutoScalingGroupName=GROUP), 403)
            refused('AccessDenied', lambda: limited.put_scaling_policy(AutoScalingGroupName=GROUP, PolicyName='mine', AdjustmentType='ExactCapacity', ScalingAdjustment=1), 403)
            refused('AccessDenied', lambda: limited.set_desired_capacity(AutoScalingGroupName='other', DesiredCapacity=3), 403)
            policy['Statement'].append({'Effect': 'Deny', 'Action': 'autoscaling:SetDesiredCapacity', 'Resource': '*'})
            team.control('PUT', '/_simulator/v1/iam/principals/scaler/policy', policy)
            refused('AccessDenied', lambda: limited.set_desired_capacity(AutoScalingGroupName=GROUP, DesiredCapacity=4), 403)
            limited.execute_policy(AutoScalingGroupName=GROUP, PolicyName='out')
            assert group(sdk)['DesiredCapacity'] == 5

            # A create with tags also needs autoscaling:CreateOrUpdateTags.
            policy = {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'autoscaling:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'autoscaling:CreateOrUpdateTags', 'Resource': '*'}]}
            team.control('PUT', '/_simulator/v1/iam/principals/tagless/policy', policy)
            tagless = team.client('autoscaling', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'tagless'})['AccessToken'])
            refused('AccessDenied', lambda: tagless.create_auto_scaling_group(AutoScalingGroupName='tagged', LaunchConfigurationName='shop-lc',
                MinSize=0, MaxSize=1, Tags=[{'Key': 'k', 'Value': 'v'}]), 403)
            assert sdk.describe_auto_scaling_groups(AutoScalingGroupNames=['tagged'])['AutoScalingGroups'] == []
            tagless.create_auto_scaling_group(AutoScalingGroupName='untagged', LaunchConfigurationName='shop-lc', MinSize=0, MaxSize=1)
            tagless.delete_auto_scaling_group(AutoScalingGroupName='untagged')

            # The other Region shares nothing.
            tokyo = team.client('autoscaling', region='ap-northeast-1')
            assert tokyo.describe_auto_scaling_groups()['AutoScalingGroups'] == [] and tokyo.describe_policies()['ScalingPolicies'] == []
            refused('ValidationError', lambda: tokyo.set_desired_capacity(AutoScalingGroupName=GROUP, DesiredCapacity=2), 400)
            refused('UnknownOperationException', lambda: sdk.describe_scaling_activities(AutoScalingGroupName=GROUP), 501)

            sdk.delete_auto_scaling_group(AutoScalingGroupName=GROUP)
            assert sdk.describe_policies()['ScalingPolicies'] == [] and sdk.describe_auto_scaling_groups()['AutoScalingGroups'] == []
            sdk.delete_launch_configuration(LaunchConfigurationName='shop-lc')
            assert sdk.describe_launch_configurations()['LaunchConfigurations'] == []
        finally:
            team.stop()
    print('Group and policy lifecycle, bounded capacity changes, cooldown across a restart, participant policy, Region isolation and cleanup passed.')


if __name__ == '__main__':
    main()
