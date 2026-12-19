"""Drive the Amazon WorkSpaces Instances control-plane workflow with boto3.

Against the built binary (dist/tenkacloud-simulator) and the pinned boto3, this
script launches WorkSpace Instances, waits for ALLOCATED, pages the list,
associates volumes, restarts the process, checks that the records, states and
associations survived, then deletes everything and waits for DEALLOCATED. No
CI step runs it; run it by hand: python -B test/e2e/workspaces_instances_workflow.py
"""
import tempfile
import time

from aws_catalog import Team, refused


def until(read, state):
    expires = time.monotonic() + 30
    while True:
        current = read()['ProvisionState']
        if current == state:
            return
        assert time.monotonic() < expires, f'stayed {current}, wanted {state}'
        time.sleep(0.25)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('workspaces-instances')
            ids = []
            for i in range(3):
                ids.append(sdk.create_workspace_instance(ManagedInstance={}, ClientToken=f'desk-{i}',
                                                         Tags=[{'Key': 'desk', 'Value': str(i)}])['WorkspaceInstanceId'])
            assert sdk.create_workspace_instance(ManagedInstance={}, ClientToken='desk-0',
                                                 Tags=[{'Key': 'desk', 'Value': '0'}])['WorkspaceInstanceId'] == ids[0]
            refused('ConflictException', lambda: sdk.create_workspace_instance(ManagedInstance={}, ClientToken='desk-0'), 409)
            refused('ValidationException', lambda: sdk.create_workspace_instance(ManagedInstance={'InstanceType': 't3.large'}), 400)
            assert sdk.get_workspace_instance(WorkspaceInstanceId=ids[0])['ProvisionState'] == 'ALLOCATING'
            for i in ids:
                until(lambda: sdk.get_workspace_instance(WorkspaceInstanceId=i), 'ALLOCATED')
            # Two pages of two and one.
            first = sdk.list_workspace_instances(MaxResults=2)
            second = sdk.list_workspace_instances(MaxResults=2, NextToken=first['NextToken'])
            listed = [w['WorkspaceInstanceId'] for w in first['WorkspaceInstances'] + second['WorkspaceInstances']]
            assert listed == ids and 'NextToken' not in second, listed
            volumes = [sdk.create_volume(AvailabilityZone='us-east-1a')['VolumeId'] for _ in range(2)]
            sdk.associate_volume(WorkspaceInstanceId=ids[0], VolumeId=volumes[0], Device='xvdf')
            refused('ConflictException', lambda: sdk.associate_volume(WorkspaceInstanceId=ids[0], VolumeId=volumes[1], Device='xvdf'), 409)
            sdk.associate_volume(WorkspaceInstanceId=ids[0], VolumeId=volumes[1], Device='xvdg')
            refused('ConflictException', lambda: sdk.delete_volume(VolumeId=volumes[0]), 409)
            team.stop()
            team.start()
            sdk = team.client('workspaces-instances')
            assert [w['ProvisionState'] for w in sdk.list_workspace_instances()['WorkspaceInstances']] == ['ALLOCATED'] * 3
            assert sdk.list_tags_for_resource(WorkspaceInstanceId=ids[2])['Tags'] == [{'Key': 'desk', 'Value': '2'}]
            refused('ConflictException', lambda: sdk.delete_volume(VolumeId=volumes[1]), 409)
            sdk.disassociate_volume(WorkspaceInstanceId=ids[0], VolumeId=volumes[1], Device='xvdg')
            sdk.delete_volume(VolumeId=volumes[1])
            # Deleting the instance disassociates its remaining volume.
            for i in ids:
                sdk.delete_workspace_instance(WorkspaceInstanceId=i)
            refused('ConflictException', lambda: sdk.delete_workspace_instance(WorkspaceInstanceId=ids[0]), 409)
            for i in ids:
                until(lambda: sdk.get_workspace_instance(WorkspaceInstanceId=i), 'DEALLOCATED')
            sdk.delete_volume(VolumeId=volumes[0])
            refused('ResourceNotFoundException', lambda: sdk.delete_volume(VolumeId=volumes[0]), 404)
            assert len(sdk.list_workspace_instances(ProvisionStates=['ALLOCATED'])['WorkspaceInstances']) == 0
            print('WorkSpaces Instances workflow: OK')
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()
