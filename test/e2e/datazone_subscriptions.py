"""Drive Amazon DataZone publishing, search and subscription approval with boto3, across a restart.

Two participants own one project each: alice publishes a custom asset, bob finds it and requests
access, alice decides. A third participant with DataZone permissions but no project is refused.
Nothing is granted by an approved subscription. Run by hand against the built binary (it is not
part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/datazone_subscriptions.py
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

ALLOW_DATAZONE = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'datazone:*', 'Resource': '*'}]}


def refused(call, code, status, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        got = error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
        assert got == (code, status), got
        return error.response
    raise AssertionError('expected ' + code)


def participant(team, name, policy):
    team.control('PUT', '/_simulator/v1/iam/principals/' + name + '/policy', policy)
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def fixture_decisions(team, saved):
    """Decide requests of a second participant on the catalog fixture's listing.

    The fixture runs as the team administrator, who owns both of its projects, so its own request
    is approved at once. Here a participant with two projects of its own asks twice; the
    administrator accepts one request and rejects the other, the participant withdraws the
    rejected one, and the administrator revokes the approved subscription so that the fixture's
    cleanup can delete the asset. Returns the operations called.
    """
    token = participant(team, 'fixture-bob', ALLOW_DATAZONE)
    bob, admin = team.client('datazone', token=token), team.client('datazone')
    domain, listing = saved['domain'], saved['listing']
    projects = [bob.create_project(domainIdentifier=domain, name='fixture-bob-' + n)['id'] for n in ('a', 'b')]
    requests = [bob.create_subscription_request(domainIdentifier=domain, requestReason='fixture ' + p, subscribedListings=[{'identifier': listing}],
                                                subscribedPrincipals=[{'project': {'identifier': p}}]) for p in projects]
    assert [r['status'] for r in requests] == ['PENDING', 'PENDING'], requests
    accepted = admin.accept_subscription_request(domainIdentifier=domain, identifier=requests[0]['id'], decisionComment='fixture')
    assert accepted['status'] == 'ACCEPTED' and accepted['reviewerId'] == 'simulator-admin', accepted
    rejected = admin.reject_subscription_request(domainIdentifier=domain, identifier=requests[1]['id'])
    assert rejected['status'] == 'REJECTED', rejected
    bob.delete_subscription_request(domainIdentifier=domain, identifier=requests[1]['id'])
    [subscription] = admin.list_subscriptions(domainIdentifier=domain, subscriptionRequestIdentifier=requests[0]['id'])['items']
    assert admin.revoke_subscription(domainIdentifier=domain, identifier=subscription['id'])['status'] == 'REVOKED'
    saved.update(bob_project_a=projects[0], bob_project_b=projects[1])
    return {'CreateSubscriptionRequest', 'AcceptSubscriptionRequest', 'RejectSubscriptionRequest', 'DeleteSubscriptionRequest',
            'ListSubscriptions', 'RevokeSubscription'}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            tokens = {name: participant(team, name, ALLOW_DATAZONE) for name in ('alice', 'bob', 'eve')}
            tokens['mallory'] = participant(team, 'mallory', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'datazone:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'datazone:SearchListings', 'Resource': '*'}]})

            def clients():
                return {name: team.client('datazone', token=token) for name, token in tokens.items()}

            dz = clients()
            admin = team.client('datazone')
            domain = admin.create_domain(name='e2e-catalog', domainExecutionRole='arn:aws:iam::000000000000:role/dz')['id']
            publisher = dz['alice'].create_project(domainIdentifier=domain, name='publisher')
            assert publisher['createdBy'] == 'alice', publisher
            consumer = dz['bob'].create_project(domainIdentifier=domain, name='consumer')['id']
            mallory_project = dz['mallory'].create_project(domainIdentifier=domain, name='mallory')['id']
            publisher = publisher['id']

            asset_type = dz['alice'].create_asset_type(domainIdentifier=domain, name='Report', owningProjectIdentifier=publisher, formsInput={})
            assert asset_type['revision'] == '1' and asset_type['formsOutput'] == {}, asset_type
            refused(dz['bob'].create_asset_type, 'AccessDeniedException', 403, domainIdentifier=domain, name='Stolen',
                    owningProjectIdentifier=publisher, formsInput={})
            asset = dz['alice'].create_asset(domainIdentifier=domain, name='Quarterly sales', description='Sales by quarter',
                                             owningProjectIdentifier=publisher, typeIdentifier='Report', clientToken='e2e-asset')
            again = dz['alice'].create_asset(domainIdentifier=domain, name='Quarterly sales', description='Sales by quarter',
                                             owningProjectIdentifier=publisher, typeIdentifier='Report', clientToken='e2e-asset')
            assert again['id'] == asset['id'] and asset['revision'] == '1', (asset, again)
            assert asset['createdAt'].year >= 2026, asset['createdAt']
            change = dz['alice'].create_listing_change_set(domainIdentifier=domain, action='PUBLISH', entityType='ASSET', entityIdentifier=asset['id'])
            assert change['status'] == 'ACTIVE' and change['listingRevision'] == '1', change
            listing = change['listingId']

            found = dz['bob'].search_listings(domainIdentifier=domain, searchText='sales')
            assert found['totalMatchCount'] == 1 and found['items'][0]['assetListing']['listingId'] == listing, found
            refused(dz['eve'].search_listings, 'AccessDeniedException', 403, domainIdentifier=domain)
            refused(dz['mallory'].search_listings, 'AccessDeniedException', 403, domainIdentifier=domain)
            refused(dz['bob'].get_asset, 'AccessDeniedException', 403, domainIdentifier=domain, identifier=asset['id'])
            got = dz['bob'].get_listing(domainIdentifier=domain, identifier=listing)
            assert got['item']['assetListing']['assetId'] == asset['id'] and got['status'] == 'ACTIVE', got

            request = dz['bob'].create_subscription_request(domainIdentifier=domain, requestReason='Quarterly planning',
                                                            subscribedListings=[{'identifier': listing}],
                                                            subscribedPrincipals=[{'project': {'identifier': consumer}}])
            assert request['status'] == 'PENDING' and request['createdBy'] == 'bob', request
            refused(dz['bob'].accept_subscription_request, 'AccessDeniedException', 403, domainIdentifier=domain, identifier=request['id'])
            refused(dz['eve'].get_subscription_request_details, 'AccessDeniedException', 403, domainIdentifier=domain, identifier=request['id'])
            refused(dz['mallory'].create_subscription_request, 'AccessDeniedException', 403, domainIdentifier=domain, requestReason='borrowed',
                    subscribedListings=[{'identifier': listing}], subscribedPrincipals=[{'project': {'identifier': consumer}}])
            pending = dz['alice'].list_subscription_requests(domainIdentifier=domain, approverProjectId=publisher)['items']
            assert [r['id'] for r in pending] == [request['id']], pending
            accepted = dz['alice'].accept_subscription_request(domainIdentifier=domain, identifier=request['id'], decisionComment='ok')
            assert accepted['status'] == 'ACCEPTED' and accepted['reviewerId'] == 'alice', accepted
            refused(dz['alice'].reject_subscription_request, 'ConflictException', 409, domainIdentifier=domain, identifier=request['id'])
            [subscription] = dz['bob'].list_subscriptions(domainIdentifier=domain, owningProjectId=consumer)['items']
            assert subscription['status'] == 'APPROVED' and subscription['subscriptionRequestId'] == request['id'], subscription
            # Another Region sees none of it.
            refused(team.client('datazone', token=tokens['bob'], region='ap-northeast-1').get_listing, 'ResourceNotFoundException', 404,
                    domainIdentifier=domain, identifier=listing)

            team.stop()
            team.start()
            # Access tokens do not outlive the process; the policies do.
            for name in tokens:
                tokens[name] = team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']
            dz = clients()
            admin = team.client('datazone')
            after = dz['bob'].get_subscription(domainIdentifier=domain, identifier=subscription['id'])
            assert after['status'] == 'APPROVED' and after['subscribedListing']['revision'] == '1', after
            assert dz['alice'].get_subscription_request_details(domainIdentifier=domain, identifier=request['id'])['decisionComment'] == 'ok'

            # Unpublishing hides the listing and keeps the subscription; deleting the asset waits
            # for the revocation and then removes the history with it.
            dz['alice'].create_listing_change_set(domainIdentifier=domain, action='UNPUBLISH', entityType='ASSET', entityIdentifier=asset['id'])
            assert dz['bob'].search_listings(domainIdentifier=domain)['items'] == []
            assert dz['bob'].get_subscription(domainIdentifier=domain, identifier=subscription['id'])['status'] == 'APPROVED'
            refused(dz['alice'].delete_asset, 'ConflictException', 409, domainIdentifier=domain, identifier=asset['id'])
            refused(dz['bob'].revoke_subscription, 'AccessDeniedException', 403, domainIdentifier=domain, identifier=subscription['id'])
            revoked = dz['alice'].revoke_subscription(domainIdentifier=domain, identifier=subscription['id'])
            assert revoked['status'] == 'REVOKED', revoked
            refused(dz['bob'].delete_project, 'ValidationException', 400, domainIdentifier=domain, identifier=consumer)
            dz['alice'].delete_asset(domainIdentifier=domain, identifier=asset['id'])
            refused(dz['bob'].get_subscription, 'ResourceNotFoundException', 404, domainIdentifier=domain, identifier=subscription['id'])
            dz['alice'].delete_asset_type(domainIdentifier=domain, identifier='Report')
            dz['bob'].delete_project(domainIdentifier=domain, identifier=consumer)
            dz['mallory'].delete_project(domainIdentifier=domain, identifier=mallory_project)
            dz['alice'].delete_project(domainIdentifier=domain, identifier=publisher)
            assert admin.delete_domain(identifier=domain)['status'] == 'DELETING'
            print('datazone subscriptions: ok')
        finally:
            team.stop()


if __name__ == '__main__':
    main()
