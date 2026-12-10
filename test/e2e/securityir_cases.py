"""Drive self-managed Security Incident Response cases through the official SDK against the built binary."""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

TEAM = [{'name': 'Alice Example', 'jobTitle': 'Security lead', 'email': 'alice@example.com'},
        {'name': 'Bob Example', 'jobTitle': 'Engineer', 'email': 'bob@example.com'}]
CASE = {'resolverType': 'Self', 'title': 'Unexpected sign-ins', 'description': 'Console sign-ins from unknown addresses',
        'engagementType': 'Security Incident', 'reportedIncidentStartDate': '2026-11-01T00:00:00Z',
        'impactedAccounts': ['000000000000'], 'watchers': [{'email': 'watcher@example.com', 'name': 'Wanda'}]}


def refused(code, status, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code and error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return error.response
    raise AssertionError('expected ' + code)


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-ir-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-ir-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            ir = a.client('security-ir')
            refused('SecurityIncidentResponseNotActiveException', 400, lambda: ir.create_case(**CASE))
            ir.create_membership(membershipName='exercise-ir', incidentResponseTeam=TEAM)
            refused('ValidationException', 400, lambda: ir.create_case(**{**CASE, 'resolverType': 'AWS'}))
            case = ir.create_case(**CASE, tags={'exercise': 'ir'}, clientToken='one')['caseId']
            assert len(case) == 10 and ir.create_case(**CASE, tags={'exercise': 'ir'}, clientToken='one')['caseId'] == case
            got = ir.get_case(caseId=case)
            assert got['caseStatus'] == 'Submitted' and got['resolverType'] == 'Self' and 'closedDate' not in got and 'pendingAction' not in got, got
            tags = ir.list_tags_for_resource(resourceArn=got['caseArn'])['tags']
            assert tags == {'exercise': 'ir'}, tags
            listing = ir.list_cases()
            assert listing['total'] == 1 and listing['items'][0]['caseId'] == case
            ir.update_case(caseId=case, title='Renamed incident', watchersToAdd=[{'email': 'second@example.com'}], watchersToDelete=[{'email': 'watcher@example.com'}])
            refused('ConflictException', 409, lambda: ir.update_case_status(caseId=case, caseStatus='Containment, Eradication and Recovery'))
            assert ir.update_case_status(caseId=case, caseStatus='Detection and Analysis')['caseStatus'] == 'Detection and Analysis'
            assert ir.update_case_status(caseId=case, caseStatus='Containment, Eradication and Recovery')['caseStatus'] == 'Containment, Eradication and Recovery'
            refused('ConflictException', 409, lambda: ir.update_case_status(caseId=case, caseStatus='Submitted'))
            refused('UnknownOperationException', 501, lambda: ir.create_case_comment(caseId=case, body='note'))
            # Another team has its own database and token authority.
            assert b.client('security-ir').list_cases()['total'] == 0
            refused('ResourceNotFoundException', 404, lambda: b.client('security-ir').get_case(caseId=case))
            # A participant policy is evaluated before disclosure or change.
            a.control('PUT', '/_simulator/v1/iam/principals/ir-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['security-ir:GetCase', 'security-ir:ListCases'], 'Resource': '*'}]})
            reader = a.client('security-ir', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'ir-reader'})['AccessToken'])
            assert reader.get_case(caseId=case)['title'] == 'Renamed incident'
            refused('AccessDeniedException', 403, lambda: reader.close_case(caseId=case))
            refused('AccessDeniedException', 403, lambda: reader.create_case(**CASE))
            a.stop()
            a.start()
            ir = a.client('security-ir')
            got = ir.get_case(caseId=case)
            assert got['caseStatus'] == 'Containment, Eradication and Recovery' and got['title'] == 'Renamed incident' and [w['email'] for w in got['watchers']] == ['second@example.com'], got
            closed = ir.close_case(caseId=case)
            assert closed['caseStatus'] == 'Closed' and ir.get_case(caseId=case)['closedDate'] == closed['closedDate']
            refused('ConflictException', 409, lambda: ir.update_case(caseId=case, title='late'))
            a.stop()
            a.start()
            assert a.client('security-ir').get_case(caseId=case)['caseStatus'] == 'Closed'
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('Security Incident Response self-managed case lifecycle, refusals, isolation, IAM and restart passed.')


if __name__ == '__main__':
    main()
