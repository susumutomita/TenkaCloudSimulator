"""Drive IAM Identity Center account assignments with boto3 against the built binary.

Run by hand: python3 -B test/e2e/identitycenter_assignments.py (needs
dist/tenkacloud-simulator and the pinned boto3). No CI step runs it.
"""
import tempfile
import time

from aws_catalog import Team, refused

ACCOUNT = '000000000000'
USER = 'f81d4fae-7dec-11d0-a765-00a0c91e6bf6'
GROUP = '906769a1c2-f81d4fae-7dec-11d0-a765-00a0c91e6bf6'


def settle(read, member, request):
    """Poll one request until the simulator's two-second interval has passed."""
    deadline = time.monotonic() + 15
    while True:
        status = read(request)[member]
        if status['Status'] == 'SUCCEEDED':
            return status
        assert status['Status'] == 'IN_PROGRESS' and time.monotonic() < deadline, status
        time.sleep(0.2)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sso = team.client('sso-admin')
            instance = sso.create_instance(Name='e2e-center')['InstanceArn']
            admin = sso.create_permission_set(InstanceArn=instance, Name='Admin')['PermissionSet']['PermissionSetArn']
            audit = sso.create_permission_set(InstanceArn=instance, Name='Audit')['PermissionSet']['PermissionSetArn']

            def target(permission_set, kind, principal):
                return dict(InstanceArn=instance, TargetId=ACCOUNT, TargetType='AWS_ACCOUNT',
                            PermissionSetArn=permission_set, PrincipalType=kind, PrincipalId=principal)

            def created(request):
                return sso.describe_account_assignment_creation_status(
                    InstanceArn=instance, AccountAssignmentCreationRequestId=request)

            def deleted(request):
                return sso.describe_account_assignment_deletion_status(
                    InstanceArn=instance, AccountAssignmentDeletionRequestId=request)

            def assignments(permission_set):
                pages = sso.get_paginator('list_account_assignments').paginate(
                    InstanceArn=instance, AccountId=ACCOUNT, PermissionSetArn=permission_set,
                    PaginationConfig={'PageSize': 1})
                return [item for page in pages for item in page['AccountAssignments']]

            # A participant with no sso permission is refused before anything is stored.
            team.control('PUT', '/_simulator/v1/iam/principals/sso-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'sso:ListAccountAssignments', 'Resource': '*'},
                {'Effect': 'Allow', 'Action': 'sso:CreateAccountAssignment', 'Resource': [instance, admin]}]})
            reader = team.client('sso-admin', team.control('POST', '/_simulator/v1/access', {'Principal': 'sso-reader'})['AccessToken'])
            # The account ARN is not allowed, so the write is refused; AWS documents HTTP 400.
            refused('AccessDeniedException', lambda: reader.create_account_assignment(**target(admin, 'USER', USER)), 400)
            refused('AccessDeniedException', lambda: reader.delete_account_assignment(**target(admin, 'USER', USER)), 400)
            assert reader.list_account_assignments(InstanceArn=instance, AccountId=ACCOUNT, PermissionSetArn=admin)['AccountAssignments'] == []
            assert sso.list_account_assignment_creation_status(InstanceArn=instance)['AccountAssignmentsCreationStatus'] == []

            first = sso.create_account_assignment(**target(admin, 'USER', USER))['AccountAssignmentCreationStatus']
            assert first['Status'] == 'IN_PROGRESS' and first['TargetId'] == ACCOUNT and first['PermissionSetArn'] == admin
            assert assignments(admin) == []
            refused('ConflictException', lambda: sso.create_account_assignment(**target(admin, 'USER', USER)), 400)
            refused('ConflictException', lambda: sso.delete_account_assignment(**target(admin, 'USER', USER)), 400)
            second = sso.create_account_assignment(**target(admin, 'GROUP', GROUP))['AccountAssignmentCreationStatus']
            third = sso.create_account_assignment(**target(audit, 'USER', USER))['AccountAssignmentCreationStatus']
            for request in (first, second, third):
                done = settle(created, 'AccountAssignmentCreationStatus', request['RequestId'])
                assert done['CreatedDate'] == request['CreatedDate'] and 'FailureReason' not in done
            assert [(a['PrincipalType'], a['PrincipalId']) for a in assignments(admin)] == [('USER', USER), ('GROUP', GROUP)]
            mine = sso.list_account_assignments_for_principal(InstanceArn=instance, PrincipalType='USER', PrincipalId=USER)['AccountAssignments']
            assert [a['PermissionSetArn'] for a in mine] == [admin, audit]
            assert sso.list_accounts_for_provisioned_permission_set(InstanceArn=instance, PermissionSetArn=admin)['AccountIds'] == [ACCOUNT]
            assert sso.list_permission_sets_provisioned_to_account(InstanceArn=instance, AccountId=ACCOUNT)['PermissionSets'] == [admin, audit]

            # Refusals: another account, a filter the simulator cannot honor, an unbound operation.
            refused('ValidationException', lambda: sso.create_account_assignment(**{**target(admin, 'USER', USER), 'TargetId': '111111111111'}), 400)
            refused('ValidationException', lambda: sso.list_permission_sets_provisioned_to_account(
                InstanceArn=instance, AccountId=ACCOUNT, ProvisioningStatus='LATEST_PERMISSION_SET_PROVISIONED'), 400)
            refused('UnknownOperationException', lambda: sso.provision_permission_set(
                InstanceArn=instance, PermissionSetArn=admin, TargetType='ALL_PROVISIONED_ACCOUNTS'), 501)
            refused('ConflictException', lambda: sso.delete_permission_set(InstanceArn=instance, PermissionSetArn=admin), 400)

            # Assignments and request records survive a restart of the process.
            team.stop()
            team.start()
            sso = team.client('sso-admin')
            assert created(first['RequestId'])['AccountAssignmentCreationStatus']['Status'] == 'SUCCEEDED'
            assert len(assignments(admin)) == 2 and len(assignments(audit)) == 1
            statuses = sso.list_account_assignment_creation_status(InstanceArn=instance, Filter={'Status': 'SUCCEEDED'})['AccountAssignmentsCreationStatus']
            assert [s['RequestId'] for s in statuses] == [first['RequestId'], second['RequestId'], third['RequestId']]

            # Deletion: listed until the request succeeds, then gone; the permission set can follow.
            removal = sso.delete_account_assignment(**target(audit, 'USER', USER))['AccountAssignmentDeletionStatus']
            assert removal['Status'] == 'IN_PROGRESS' and len(assignments(audit)) == 1
            settle(deleted, 'AccountAssignmentDeletionStatus', removal['RequestId'])
            assert assignments(audit) == []
            assert [s['RequestId'] for s in sso.list_account_assignment_deletion_status(InstanceArn=instance)['AccountAssignmentsDeletionStatus']] == [removal['RequestId']]
            sso.delete_permission_set(InstanceArn=instance, PermissionSetArn=audit)
            assert sso.list_permission_sets_provisioned_to_account(InstanceArn=instance, AccountId=ACCOUNT)['PermissionSets'] == [admin]

            # Deleting the instance removes everything it held.
            sso.delete_instance(InstanceArn=instance)
            assert sso.list_instances()['Instances'] == []
            refused('ResourceNotFoundException', lambda: sso.list_account_assignment_creation_status(InstanceArn=instance), 400)
        finally:
            team.stop()
    print('Account assignment creation, status polling, paginated lists, IAM refusal, restart, deletion and cleanup passed.')


if __name__ == '__main__':
    main()
