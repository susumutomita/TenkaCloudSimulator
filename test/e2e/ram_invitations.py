"""Drive AWS RAM principal associations and invitations against the built binary.

The simulator account owns every share and can answer only the invitations
addressed to itself, so the share is created for the account's own ID. The
script uses the official boto3 client, restarts the binary, reads the same
state through the Cloudscape panel and cleans up. It is run by hand
(`python3 -B test/e2e/ram_invitations.py` with dist/tenkacloud-simulator
built); no CI step runs it.
"""
import os
import re

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
import tempfile

ACCOUNT = '000000000000'
OTHER = '111111111111'


def refused(code, function, **kwargs):
    try:
        function(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return
    raise AssertionError('expected ' + code)


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('ram')
            share = sdk.create_resource_share(name='Team share', principals=[OTHER, ACCOUNT], clientToken='e2e-create')
            arn = share['resourceShare']['resourceShareArn']
            assert share['clientToken'] == 'e2e-create' and share['resourceShare']['status'] == 'ACTIVE'
            assert sdk.create_resource_share(name='Team share', principals=[OTHER, ACCOUNT], clientToken='e2e-create')['resourceShare']['resourceShareArn'] == arn
            refused('IdempotentParameterMismatchException', sdk.create_resource_share, name='Team share', clientToken='e2e-create')
            refused('InvalidParameterException', sdk.create_resource_share, name='Org', principals=['arn:aws:organizations::000000000000:organization/o-abcdefghij'])
            refused('InvalidParameterException', sdk.create_resource_share, name='Res', resourceArns=['arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0'])
            associations = sdk.get_resource_share_associations(associationType='PRINCIPAL', resourceShareArns=[arn])['resourceShareAssociations']
            assert sorted(a['associatedEntity'] for a in associations) == [ACCOUNT, OTHER] and all(a['status'] == 'ASSOCIATED' for a in associations)
            invitations = sdk.get_resource_share_invitations()['resourceShareInvitations']
            assert len(invitations) == 1 and invitations[0]['receiverAccountId'] == ACCOUNT and invitations[0]['status'] == 'PENDING'
            team.stop()
            team.start()
            sdk = team.client('ram')
            invitation = sdk.get_resource_share_invitations(resourceShareArns=[arn])['resourceShareInvitations'][0]
            assert invitation['status'] == 'PENDING'
            with sync_playwright() as pw, pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                errors = []
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint + '/_simulator/console/#/catalog')
                choose(page, 'Catalog service', 'AWS Resource Access Manager')
                page.get_by_role('link', name='Team share', exact=True).click()
                expect(page.get_by_text('Principals, resources and invitations')).to_be_visible()
                page.get_by_role('button', name='Accept', exact=True).click()
                expect(page.get_by_text('Invitation accepted')).to_be_visible()
                assert not errors
                ctx.close()
            accepted = sdk.get_resource_share_invitations(resourceShareArns=[arn])['resourceShareInvitations'][0]
            assert accepted['status'] == 'ACCEPTED'
            refused('ResourceShareInvitationAlreadyAcceptedException', sdk.reject_resource_share_invitation, resourceShareInvitationArn=accepted['resourceShareInvitationArn'])
            gone = sdk.disassociate_resource_share(resourceShareArn=arn, principals=[OTHER])['resourceShareAssociations']
            assert gone[0]['status'] == 'DISASSOCIATED'
            assert [p['id'] for p in sdk.list_principals(resourceOwner='SELF', resourceShareArns=[arn])['principals']] == [ACCOUNT]
            sdk.delete_resource_share(resourceShareArn=arn)
            assert not sdk.get_resource_share_invitations()['resourceShareInvitations']
            assert not sdk.get_resource_shares(resourceOwner='SELF')['resourceShares']
        finally:
            team.stop()
    print('RAM share, principal associations, invitation acceptance after a restart, panel acceptance and cleanup passed.')


if __name__ == '__main__':
    main()
