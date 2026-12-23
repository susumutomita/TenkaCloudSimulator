"""Drive MediaLive pull inputs, channel attachments and a channel schedule with boto3 across a restart."""
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team


def refused(call, code, status):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def switch(name, at, attachment):
    return {'ActionName': name, 'ScheduleActionStartSettings': {'FixedModeScheduleActionStartSettings': {'Time': at}},
            'ScheduleActionSettings': {'InputSwitchSettings': {'InputAttachmentNameReference': attachment}}}


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-live-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-live-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            live = team.client('medialive')
            main_feed = live.create_input(Name='main-feed', Type='MP4_FILE',
                                          Sources=[{'Url': 's3ssl://show-bucket/main-a.mp4'}, {'Url': 's3ssl://show-bucket/main-b.mp4'}])['Input']
            slate = live.create_input(Name='slate', Type='TS_FILE',
                                      Sources=[{'Url': 's3ssl://show-bucket/slate-a.ts'}, {'Url': 's3ssl://show-bucket/slate-b.ts'}])['Input']
            assert main_feed['InputClass'] == 'STANDARD' and main_feed['State'] == 'DETACHED'
            channel = live.create_channel(Name='show', ChannelClass='STANDARD', InputAttachments=[
                {'InputId': main_feed['Id'], 'InputAttachmentName': 'main'}, {'InputId': slate['Id'], 'InputAttachmentName': 'slate'}])['Channel']
            assert channel['State'] == 'IDLE' and len(channel['InputAttachments']) == 2
            assert live.describe_input(InputId=slate['Id'])['AttachedChannels'] == [channel['Id']]
            response = refused(lambda: live.create_channel(Name='steal', ChannelClass='STANDARD', InputAttachments=[{'InputId': slate['Id']}]),
                               'UnprocessableEntityException', 422)
            assert response['ValidationErrors'][0]['ElementPath'] == 'inputAttachments[0].inputId', response
            refused(lambda: live.delete_input(InputId=slate['Id']), 'ConflictException', 409)
            live.batch_update_schedule(ChannelId=channel['Id'], Creates={'ScheduleActions': [
                switch('open', '2030-01-01T00:00:00.000Z', 'main'),
                switch('break', '2030-01-01T00:30:00.000Z', 'slate'),
                {'ActionName': 'back', 'ScheduleActionStartSettings': {'FollowModeScheduleActionStartSettings': {'ReferenceActionName': 'break', 'FollowPoint': 'END'}},
                 'ScheduleActionSettings': {'InputSwitchSettings': {'InputAttachmentNameReference': 'main'}}}]})
            refused(lambda: live.batch_update_schedule(ChannelId=channel['Id'], Deletes={'ActionNames': ['break']}), 'UnprocessableEntityException', 422)
            refused(lambda: live.update_channel(ChannelId=channel['Id'], InputAttachments=[{'InputId': main_feed['Id'], 'InputAttachmentName': 'main'}]),
                    'UnprocessableEntityException', 422)
            refused(lambda: live.start_channel(ChannelId=channel['Id']), 'UnknownOperationException', 501)
            # Another team sees nothing of this one.
            assert other.client('medialive').list_inputs()['Inputs'] == []
            refused(lambda: other.client('medialive').describe_schedule(ChannelId=channel['Id']), 'NotFoundException', 404)

            team.stop()
            team.start()
            live = team.client('medialive')
            names = [a['ActionName'] for page in live.get_paginator('describe_schedule').paginate(ChannelId=channel['Id'], PaginationConfig={'PageSize': 2})
                     for a in page['ScheduleActions']]
            assert names == ['open', 'break', 'back'], names
            live.batch_update_schedule(ChannelId=channel['Id'], Deletes={'ActionNames': ['break', 'back']})
            live.update_channel(ChannelId=channel['Id'], InputAttachments=[{'InputId': main_feed['Id'], 'InputAttachmentName': 'main'}])
            assert live.describe_input(InputId=slate['Id'])['State'] == 'DETACHED'
            live.delete_input(InputId=slate['Id'])
            live.delete_schedule(ChannelId=channel['Id'])
            live.delete_channel(ChannelId=channel['Id'])
            assert live.describe_input(InputId=main_feed['Id'])['State'] == 'DETACHED'
            live.delete_input(InputId=main_feed['Id'])
            assert live.list_inputs()['Inputs'] == [] and live.list_channels()['Channels'] == []
            print('MediaLive inputs, attachments and the channel schedule passed across a restart.')
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()


if __name__ == '__main__':
    main()
