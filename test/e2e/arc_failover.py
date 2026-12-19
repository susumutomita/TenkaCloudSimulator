"""Drive an ARC routing control failover with boto3 against the built simulator.

Creates a cluster, control panel, routing controls and safety rules through
route53-recovery-control-config, then fails over with route53-recovery-cluster:
blocked updates, an override, a wait period and a process restart. No AWS
account or network is used; the SDK is held to the loopback origin.
"""
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            config = team.client('route53-recovery-control-config')
            data = team.client('route53-recovery-cluster')
            cluster = config.create_cluster(ClusterName='failover')['Cluster']['ClusterArn']
            panel = config.create_control_panel(ClusterArn=cluster, ControlPanelName='app')['ControlPanel']['ControlPanelArn']
            east = config.create_routing_control(ClusterArn=cluster, ControlPanelArn=panel, RoutingControlName='east')['RoutingControl']['RoutingControlArn']
            west = config.create_routing_control(ClusterArn=cluster, ControlPanelArn=panel, RoutingControlName='west')['RoutingControl']['RoutingControlArn']
            keep = config.create_safety_rule(AssertionRule={'ControlPanelArn': panel, 'Name': 'one-region', 'AssertedControls': [east, west],
                'RuleConfig': {'Type': 'ATLEAST', 'Threshold': 1, 'Inverted': False}, 'WaitPeriodMs': 0})['AssertionRule']['SafetyRuleArn']
            gate = config.create_routing_control(ClusterArn=cluster, ControlPanelArn=panel, RoutingControlName='gate')['RoutingControl']['RoutingControlArn']
            lock = config.create_safety_rule(GatingRule={'ControlPanelArn': panel, 'Name': 'lock', 'GatingControls': [gate], 'TargetControls': [east, west],
                'RuleConfig': {'Type': 'OR', 'Threshold': 1, 'Inverted': False}, 'WaitPeriodMs': 1500})['GatingRule']['SafetyRuleArn']

            def state(arn):
                return data.get_routing_control_state(RoutingControlArn=arn)['RoutingControlState']

            # The gate is Off: the targets are locked. Open it, then fail over to east.
            error = refused(lambda: data.update_routing_control_state(RoutingControlArn=east, RoutingControlState='On'), 'ConflictException')
            assert lock in error['Error']['Message']
            data.update_routing_control_state(RoutingControlArn=gate, RoutingControlState='On')
            data.update_routing_control_state(RoutingControlArn=east, RoutingControlState='On')
            # The wait period of the lock rule refuses an immediate second change.
            refused(lambda: data.update_routing_control_states(UpdateRoutingControlStateEntries=[
                {'RoutingControlArn': west, 'RoutingControlState': 'On'}, {'RoutingControlArn': east, 'RoutingControlState': 'Off'}]), 'ConflictException')
            assert (state(east), state(west)) == ('On', 'Off')
            time.sleep(1.7)
            data.update_routing_control_states(UpdateRoutingControlStateEntries=[
                {'RoutingControlArn': west, 'RoutingControlState': 'On'}, {'RoutingControlArn': east, 'RoutingControlState': 'Off'}])
            assert (state(east), state(west)) == ('Off', 'On')
            # Turning the last On control Off would break the assertion.
            time.sleep(1.7)
            refused(lambda: data.update_routing_control_state(RoutingControlArn=west, RoutingControlState='Off'), 'ConflictException')
            data.update_routing_control_state(RoutingControlArn=west, RoutingControlState='Off', SafetyRulesToOverride=[keep])
            assert (state(east), state(west)) == ('Off', 'Off')
            listed = data.list_routing_controls(ControlPanelArn=panel)['RoutingControls']
            assert sorted(c['RoutingControlName'] for c in listed) == ['east', 'gate', 'west']

            team.stop()
            team.start()
            config = team.client('route53-recovery-control-config')
            data = team.client('route53-recovery-cluster')
            assert (state(east), state(gate)) == ('Off', 'On')
            assert config.describe_safety_rule(SafetyRuleArn=lock)['GatingRule']['WaitPeriodMs'] == 1500
            refused(lambda: data.update_routing_control_state(RoutingControlArn=west, RoutingControlState='Off'), 'ConflictException')
            data.update_routing_control_state(RoutingControlArn=west, RoutingControlState='On', SafetyRulesToOverride=[lock])
            assert state(west) == 'On'

            for arn in (lock, keep):
                config.delete_safety_rule(SafetyRuleArn=arn)
            for arn in (east, west, gate):
                config.delete_routing_control(RoutingControlArn=arn)
            config.delete_control_panel(ControlPanelArn=panel)
            config.delete_cluster(ClusterArn=cluster)
            assert config.list_clusters()['Clusters'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('ARC failover workflow passed')


if __name__ == '__main__':
    main()
