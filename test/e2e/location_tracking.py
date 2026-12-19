"""Drive Amazon Location geofences, trackers and the local event log against the built binary.

Run by hand: python3 -B test/e2e/location_tracking.py (needs dist/tenkacloud-simulator and
the pinned boto3). No CI step runs this script.
"""
import datetime
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team

COLLECTION = 'arn:aws:geo:us-east-1:000000000000:geofence-collection/yard'


def location(team, token=None):
    client = team.client('location', token)
    # The official cp.tracking., tracking. and geofencing. host prefixes cannot address loopback.
    client.meta.config.inject_host_prefix = False
    return client


def events(team):
    return [e['detail'] for e in reversed(team.control('GET', '/_simulator/v1/location/us-east-1/events')['events'])
            if e['detail-type'] == 'Location Geofence Event']


def refused(call, code, **args):
    try:
        call(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return
    raise AssertionError(f'{call.__name__} was not refused')


def main():
    now = datetime.datetime.now(datetime.timezone.utc)
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            geo = location(team)
            geo.create_geofence_collection(CollectionName='yard')
            geo.create_tracker(TrackerName='fleet', PositionFiltering='DistanceBased', EventBridgeEnabled=True)
            ring = [[139.70, 35.60], [139.72, 35.60], [139.72, 35.62], [139.70, 35.62], [139.70, 35.60]]
            put = geo.batch_put_geofence(CollectionName='yard', Entries=[
                {'GeofenceId': 'dock', 'Geometry': {'Polygon': [ring]}, 'GeofenceProperties': {'type': 'dock'}},
                {'GeofenceId': 'gate', 'Geometry': {'Circle': {'Center': [139.75, 35.65], 'Radius': 250}}},
                {'GeofenceId': 'bad', 'Geometry': {'Polygon': [list(reversed(ring))]}}])
            assert [s['GeofenceId'] for s in put['Successes']] == ['dock', 'gate'], put
            assert [e['GeofenceId'] for e in put['Errors']] == ['bad'], put
            assert geo.describe_geofence_collection(CollectionName='yard')['GeofenceCount'] == 2
            geo.associate_tracker_consumer(TrackerName='fleet', ConsumerArn=COLLECTION)
            refused(geo.associate_tracker_consumer, 'ConflictException', TrackerName='fleet', ConsumerArn=COLLECTION)

            def move(device, lon, lat, seconds):
                result = geo.batch_update_device_position(TrackerName='fleet', Updates=[
                    {'DeviceId': device, 'SampleTime': now + datetime.timedelta(seconds=seconds), 'Position': [lon, lat]}])
                assert result['Errors'] == [], result

            move('truck', 139.60, 35.50, -50)
            move('truck', 139.71, 35.61, -40)
            move('truck', 139.71, 35.6101, -30)  # about 11 m: DistanceBased ignores it
            move('truck', 139.75, 35.65, -20)
            assert [(e['EventType'], e['GeofenceId']) for e in events(team)] == [('ENTER', 'dock'), ('EXIT', 'dock'), ('ENTER', 'gate')], events(team)
            history = geo.get_device_position_history(TrackerName='fleet', DeviceId='truck', MaxResults=2)
            assert len(history['DevicePositions']) == 2 and 'NextToken' in history, history
            rest = geo.get_device_position_history(TrackerName='fleet', DeviceId='truck', NextToken=history['NextToken'])
            assert len(rest['DevicePositions']) == 1 and 'NextToken' not in rest, rest
            evaluated = geo.batch_evaluate_geofences(CollectionName='yard', DevicePositionUpdates=[
                {'DeviceId': 'walker', 'SampleTime': now, 'Position': [139.71, 35.61]}])
            assert evaluated['Errors'] == [], evaluated
            assert events(team)[-1]['DeviceId'] == 'walker'
            refused(geo.get_device_position, 'ResourceNotFoundException', TrackerName='fleet', DeviceId='nobody')
            refused(geo.forecast_geofence_events, 'UnknownOperationException', CollectionName='yard', DeviceState={'Position': [139.71, 35.61]}, TimeHorizonMinutes=5)
            other = team.client('location', region='ap-northeast-1')
            other.meta.config.inject_host_prefix = False
            assert other.list_geofence_collections()['Entries'] == []
            team.stop()
            team.start()
            geo = location(team)
            latest = geo.get_device_position(TrackerName='fleet', DeviceId='truck')
            assert latest['Position'] == [139.75, 35.65], latest
            assert geo.get_geofence(CollectionName='yard', GeofenceId='dock')['GeofenceProperties'] == {'type': 'dock'}
            assert geo.list_tracker_consumers(TrackerName='fleet')['ConsumerArns'] == [COLLECTION]
            move('truck', 139.60, 35.50, -10)
            assert [(e['EventType'], e['GeofenceId']) for e in events(team)][-1] == ('EXIT', 'gate'), events(team)
            geo.batch_delete_device_position_history(TrackerName='fleet', DeviceIds=['truck'])
            refused(geo.get_device_position, 'ResourceNotFoundException', TrackerName='fleet', DeviceId='truck')
            geo.delete_tracker(TrackerName='fleet')
            geo.delete_geofence_collection(CollectionName='yard')
            assert geo.list_trackers()['Entries'] == [] and geo.list_geofence_collections()['Entries'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('Amazon Location geofence and tracker workflow passed')


if __name__ == '__main__':
    main()
