"""Drive the Amazon GameLift Streams control plane against the built binary.

Run by hand: python3 -B test/e2e/gameliftstreams_control.py (needs
dist/tenkacloud-simulator and the pinned boto3). No CI step runs this script.
"""
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team


def refused(call, code, status, **args):
    try:
        call(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError(f'{call.__name__} was not refused')


def application(gls, executable, **extra):
    return gls.create_application(Description='demo', RuntimeEnvironment={'Type': 'PROTON', 'Version': '20241007'},
                                  ExecutablePath=executable, ApplicationSourceUri='s3://stream-games/build', **extra)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            s3, gls = team.client('s3'), team.client('gameliftstreams')
            s3.create_bucket(Bucket='stream-games')
            s3.put_object(Bucket='stream-games', Key='build/bin/game.exe', Body=b'MZ')
            ready = application(gls, 'bin/game.exe')
            assert ready['Status'] == 'READY' and ready['ReplicationStatuses'] == [{'Location': 'us-east-1', 'Status': 'COMPLETED'}], ready
            missing = application(gls, 'bin/other.exe')
            assert missing['Status'] == 'ERROR' and missing['StatusReason'] == 'accessDenied', missing
            refused(application, 'ValidationException', 400, gls=gls, executable='bin/game.sh')
            # Removing the object afterwards does not change a READY application.
            second = application(gls, 'bin/game.exe')
            s3.delete_object(Bucket='stream-games', Key='build/bin/game.exe')
            assert gls.get_application(Identifier=second['Id'])['Status'] == 'READY'

            group = gls.create_stream_group(Description='players', StreamClass='gen5n_high', DefaultApplicationIdentifier=ready['Arn'],
                                            LocationConfigurations=[{'LocationName': 'ap-northeast-1', 'OnDemandCapacity': 2}])
            assert group['Status'] == 'ACTIVATING', group
            states = {s['LocationName']: s for s in group['LocationStates']}
            assert set(states) == {'us-east-1', 'ap-northeast-1'} and states['us-east-1']['AlwaysOnCapacity'] == 2, states
            assert (group['ExpiresAt'] - group['CreatedAt']).days == 365, group
            got = gls.get_stream_group(Identifier=group['Id'])
            assert got['Status'] == 'ACTIVE' and got['DefaultApplication']['Arn'] == ready['Arn'], got
            refused(gls.associate_applications, 'ValidationException', 400, Identifier=group['Id'], ApplicationIdentifiers=[missing['Id']])
            linked = gls.associate_applications(Identifier=group['Arn'], ApplicationIdentifiers=[second['Id']])
            assert linked['ApplicationArns'] == [second['Arn']], linked
            refused(gls.delete_application, 'ValidationException', 400, Identifier=second['Id'])
            refused(gls.update_stream_group, 'ValidationException', 400, Identifier=group['Id'],
                    LocationConfigurations=[{'LocationName': 'us-east-1', 'AlwaysOnCapacity': 3}])
            refused(gls.remove_stream_group_locations, 'ValidationException', 400, Identifier=group['Id'], Locations=['us-east-1'])
            session = gls.start_stream_session(Identifier=group['Id'], Protocol='WebRTC', SignalRequest='offer', ApplicationIdentifier=ready['Id'])
            assert session['Status'] == 'ERROR' and session['StatusReason'] == 'placementTimeout' and 'SignalResponse' not in session, session
            other = team.client('gameliftstreams', region='ap-northeast-1')
            assert other.list_stream_groups()['Items'] == [] and other.list_applications()['Items'] == []
            refused(other.get_stream_group, 'ResourceNotFoundException', 404, Identifier=group['Id'])

            team.stop()
            team.start()
            gls = team.client('gameliftstreams')
            got = gls.get_stream_group(Identifier=group['Arn'])
            assert sorted(got['AssociatedApplications']) == sorted([ready['Arn'], second['Arn']]), got
            assert gls.get_application(Identifier=second['Id'])['AssociatedStreamGroups'] == [group['Arn']]
            gls.disassociate_applications(Identifier=group['Id'], ApplicationIdentifiers=[ready['Id']])
            assert gls.get_stream_group(Identifier=group['Id'])['DefaultApplication']['Arn'] == second['Arn']
            gls.delete_stream_group(Identifier=group['Id'])
            for app in (ready, missing, second):
                gls.delete_application(Identifier=app['Id'])
            assert gls.list_stream_groups()['Items'] == [] and gls.list_applications()['Items'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('Amazon GameLift Streams control plane workflow passed')


if __name__ == '__main__':
    main()
