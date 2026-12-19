"""Exercise local X-Ray trace ingest, trace reads, sampling rules and their bounds with the official SDK.

Runs one real simulator binary on loopback. No AWS account or network.
"""
from datetime import datetime, timedelta, timezone
import json
import os
import tempfile
import time

from aws_catalog import Team, refused

ACCOUNT = '000000000000'


def trace_id(at):
    return f'1-{int(at):08x}-{os.urandom(12).hex()}'


def segment(trace, ident, start, **members):
    document = {'trace_id': trace, 'id': ident, 'name': 'checkout', 'start_time': start, 'end_time': start + 1.5}
    document.update(members)
    return json.dumps({k: v for k, v in document.items() if v is not None})


def fixture_values():
    """Run-time values of test/e2e/catalog_fixtures/xray.json: a current trace, one segment and a window."""
    now = int(time.time())
    trace = trace_id(now - 5)
    document = segment(trace, 'aaaaaaaaaaaaaaaa', now - 5, fault=True, user='fixture-user', annotations={'tier': 'gold'},
                       http={'request': {'method': 'GET', 'url': 'https://shop.example/cart'}, 'response': {'status': 503}})
    return {'trace_id': trace, 'missing_trace_id': trace_id(now - 6), 'segment_document': document,
            'window_start': datetime.fromtimestamp(now - 3600, timezone.utc), 'window_end': datetime.fromtimestamp(now + 60, timezone.utc)}


def principal(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def summaries(client, start, end, **extra):
    pages = client.get_paginator('get_trace_summaries').paginate(StartTime=start, EndTime=end, **extra)
    return [summary for page in pages for summary in page['TraceSummaries']]


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            xray = team.client('xray')
            tokyo = team.client('xray', region='ap-northeast-1')
            now = int(time.time())
            start, end = datetime.fromtimestamp(now - 3600, timezone.utc), datetime.fromtimestamp(now + 120, timezone.utc)
            trace = trace_id(now - 10)
            root_open = segment(trace, 'aaaaaaaaaaaaaaaa', now - 10, end_time=None, in_progress=True)
            child = segment(trace, 'bbbbbbbbbbbbbbbb', now - 9.5, parent_id='aaaaaaaaaaaaaaaa', name='inventory', throttle=True, user='bob')

            # Every document is judged on its own: refusals are reported, the valid ones are stored.
            sent = [root_open, '{', segment(trace, 'SHOUTING', now), segment(trace_id(now - 31 * 86400), 'cccccccccccccccc', now),
                    segment(trace_id(now + 3600), 'dddddddddddddddd', now), segment(trace, 'eeeeeeeeeeeeeeee', now, type='subsegment'), child]
            unprocessed = xray.put_trace_segments(TraceSegmentDocuments=sent)['UnprocessedTraceSegments']
            assert [u['ErrorCode'] for u in unprocessed] == ['ParseError', 'InvalidId', 'TraceIdTimeOutOfRange', 'TraceIdTimeOutOfRange', 'UnsupportedDocument'], unprocessed
            assert [u.get('Id') for u in unprocessed] == [None, 'SHOUTING', 'cccccccccccccccc', 'dddddddddddddddd', 'eeeeeeeeeeeeeeee'], unprocessed
            assert all(u['Message'] for u in unprocessed)

            missing = trace_id(now - 20)
            read = xray.batch_get_traces(TraceIds=[trace, missing, 'not-a-trace'])
            assert read['UnprocessedTraceIds'] == [missing, 'not-a-trace'], read
            [stored] = read['Traces']
            assert stored['Id'] == trace and stored['LimitExceeded'] is False and stored['Duration'] == 2.0, stored
            assert stored['Segments'] == [{'Id': 'aaaaaaaaaaaaaaaa', 'Document': root_open}, {'Id': 'bbbbbbbbbbbbbbbb', 'Document': child}], stored
            [partial] = summaries(xray, start, end)
            assert partial['Id'] == trace and partial['IsPartial'] is True and 'ResponseTime' not in partial, partial

            # Sending the same trace_id and id again completes the in-progress segment.
            root = segment(trace, 'aaaaaaaaaaaaaaaa', now - 10, end_time=now - 7, fault=True, user='alice', annotations={'tier': 'gold', 'retries': 2},
                           http={'request': {'method': 'POST', 'url': 'https://shop.example/cart', 'client_ip': '203.0.113.7'}, 'response': {'status': 502}})
            assert xray.put_trace_segments(TraceSegmentDocuments=[root])['UnprocessedTraceSegments'] == []
            [stored] = xray.batch_get_traces(TraceIds=[trace])['Traces']
            assert [s['Document'] for s in stored['Segments']] == [root, child] and stored['Duration'] == 3.0, stored
            [done] = summaries(xray, start, end)
            assert done['IsPartial'] is False and done['Duration'] == 3.0 and done['ResponseTime'] == 3.0, done
            assert done['HasFault'] is True and done['HasError'] is False and done['HasThrottle'] is True, done
            assert done['Http'] == {'HttpURL': 'https://shop.example/cart', 'HttpMethod': 'POST', 'ClientIp': '203.0.113.7', 'HttpStatus': 502}, done
            assert done['Users'] == [{'UserName': 'alice'}, {'UserName': 'bob'}], done
            assert done['Annotations'] == {'tier': [{'AnnotationValue': {'StringValue': 'gold'}}], 'retries': [{'AnnotationValue': {'NumberValue': 2.0}}]}, done
            assert done['StartTime'] == datetime.fromtimestamp(now - 10, timezone.utc), done
            assert set(done) == {'Id', 'StartTime', 'Duration', 'ResponseTime', 'HasFault', 'HasError', 'HasThrottle', 'IsPartial', 'Http', 'Users', 'Annotations'}, done

            # The official paginator walks every page, newest first, without gaps or repeats.
            many = [trace_id(now - 100 - i) for i in range(130)]
            assert xray.put_trace_segments(TraceSegmentDocuments=[segment(t, 'aaaaaaaaaaaaaaaa', now - 100) for t in many])['UnprocessedTraceSegments'] == []
            first = xray.get_trace_summaries(StartTime=start, EndTime=end)
            assert len(first['TraceSummaries']) == 100 and first['TracesProcessedCount'] == 100 and first['NextToken'], first.keys()
            assert [s['Id'] for s in summaries(xray, start, end)] == [trace] + many
            assert [s['Id'] for s in summaries(xray, start, end, TimeRangeType='Event')][-1] == trace
            refused('InvalidRequestException', lambda: xray.get_trace_summaries(StartTime=start, EndTime=end + timedelta(seconds=1), NextToken=first['NextToken']), 400)
            refused('InvalidRequestException', lambda: tokyo.get_trace_summaries(StartTime=start, EndTime=end, NextToken=first['NextToken']), 400)

            # Requests the simulator cannot answer truthfully are refused, not approximated.
            for extra in ({'Sampling': True}, {'FilterExpression': 'fault = true'}, {'TimeRangeType': 'Service'},
                          {'SamplingStrategy': {'Name': 'FixedRate', 'Value': 0.5}}):
                refused('InvalidRequestException', lambda extra=extra: xray.get_trace_summaries(StartTime=start, EndTime=end, **extra), 400)
            refused('InvalidRequestException', lambda: xray.get_trace_summaries(StartTime=end - timedelta(hours=6, seconds=1), EndTime=end), 400)
            refused('InvalidRequestException', lambda: xray.batch_get_traces(TraceIds=many[:6]), 400)
            refused('InvalidRequestException', lambda: xray.batch_get_traces(TraceIds=[trace], NextToken='page'), 400)
            assert len(xray.batch_get_traces(TraceIds=many[:5])['Traces']) == 5

            # Traces belong to the Region that received them.
            assert tokyo.batch_get_traces(TraceIds=[trace]) | {'ResponseMetadata': None} == {'Traces': [], 'UnprocessedTraceIds': [trace], 'ResponseMetadata': None}
            assert summaries(tokyo, start, end) == []

            # Sampling rules are stored configuration; the Default rule always exists.
            default_arn = f'arn:aws:xray:us-east-1:{ACCOUNT}:sampling-rule/Default'
            [default] = xray.get_sampling_rules()['SamplingRuleRecords']
            assert default['SamplingRule'] == {'RuleName': 'Default', 'RuleARN': default_arn, 'ResourceARN': '*', 'Priority': 10000, 'FixedRate': 0.05,
                                               'ReservoirSize': 1, 'ServiceName': '*', 'ServiceType': '*', 'Host': '*', 'HTTPMethod': '*', 'URLPath': '*',
                                               'Version': 1, 'Attributes': {}}, default
            # The rule is built in, and AWS reports its CreatedAt as the Unix epoch.
            assert default['CreatedAt'] == default['ModifiedAt'] == datetime.fromtimestamp(0, timezone.utc), default
            rule = {'RuleName': 'orders', 'ResourceARN': '*', 'Priority': 100, 'FixedRate': 0.5, 'ReservoirSize': 2, 'ServiceName': 'checkout',
                    'ServiceType': '*', 'Host': '*', 'HTTPMethod': 'GET', 'URLPath': '/cart/*', 'Version': 1,
                    'SamplingRateBoost': {'MaxRate': 0.75, 'CooldownWindowMinutes': 10}}
            created = xray.create_sampling_rule(SamplingRule=rule, Tags=[{'Key': 'team', 'Value': 'a'}])['SamplingRuleRecord']
            orders_arn = f'arn:aws:xray:us-east-1:{ACCOUNT}:sampling-rule/orders'
            assert created['SamplingRule'] == {**rule, 'RuleARN': orders_arn, 'Attributes': {}} and created['CreatedAt'] == created['ModifiedAt'], created
            refused('InvalidRequestException', lambda: xray.create_sampling_rule(SamplingRule=rule), 400)
            refused('InvalidRequestException', lambda: xray.create_sampling_rule(SamplingRule={**rule, 'RuleName': 'v2', 'Version': 2}), 400)
            refused('InvalidRequestException', lambda: xray.create_sampling_rule(SamplingRule={**rule, 'RuleName': 'named', 'RuleARN': orders_arn}), 400)
            refused('InvalidRequestException', lambda: xray.delete_sampling_rule(RuleName='Default'), 400)
            refused('InvalidRequestException', lambda: xray.delete_sampling_rule(RuleARN=default_arn), 400)
            refused('InvalidRequestException', lambda: xray.update_sampling_rule(SamplingRuleUpdate={'RuleName': 'Default', 'Priority': 1}), 400)
            refused('InvalidRequestException', lambda: xray.update_sampling_rule(SamplingRuleUpdate={'RuleName': 'missing', 'FixedRate': 0.1}), 400)
            refused('InvalidRequestException', lambda: xray.update_sampling_rule(SamplingRuleUpdate={'RuleName': 'orders', 'RuleARN': orders_arn, 'FixedRate': 0.1}), 400)
            tuned = xray.update_sampling_rule(SamplingRuleUpdate={'RuleName': 'Default', 'FixedRate': 0.1, 'ReservoirSize': 5})['SamplingRuleRecord']
            assert tuned['SamplingRule']['FixedRate'] == 0.1 and tuned['SamplingRule']['ReservoirSize'] == 5 and tuned['SamplingRule']['Priority'] == 10000, tuned
            assert tuned['CreatedAt'] == default['CreatedAt'] and tuned['ModifiedAt'] > default['ModifiedAt'], tuned
            changed = xray.update_sampling_rule(SamplingRuleUpdate={'RuleARN': orders_arn, 'Priority': 5, 'Host': 'shop.example'})['SamplingRuleRecord']
            assert changed['SamplingRule'] == {**created['SamplingRule'], 'Priority': 5, 'Host': 'shop.example'}, changed
            assert [r['SamplingRule']['RuleName'] for r in xray.get_sampling_rules()['SamplingRuleRecords']] == ['orders', 'Default']
            assert [r['SamplingRule']['RuleName'] for r in tokyo.get_sampling_rules()['SamplingRuleRecords']] == ['Default']
            xray.tag_resource(ResourceARN=orders_arn, Tags=[{'Key': 'env', 'Value': 'dev'}])
            xray.untag_resource(ResourceARN=orders_arn, TagKeys=['team'])
            assert xray.list_tags_for_resource(ResourceARN=orders_arn)['Tags'] == [{'Key': 'env', 'Value': 'dev'}]
            # The built-in Default rule refuses tags, also after an update has stored it.
            refused('InvalidRequestException', lambda: xray.tag_resource(ResourceARN=default_arn, Tags=[{'Key': 'env', 'Value': 'dev'}]), 400)
            refused('InvalidRequestException', lambda: xray.untag_resource(ResourceARN=default_arn, TagKeys=['env']), 400)
            refused('InvalidRequestException', lambda: xray.list_tags_for_resource(ResourceARN=default_arn), 400)
            refused('InvalidRequestException', lambda: tokyo.list_tags_for_resource(ResourceARN=default_arn.replace('us-east-1', 'ap-northeast-1')), 400)
            # Nothing consumes the rules: no sampling decision is served and the ingested trace is still complete.
            refused('UnknownOperationException', lambda: xray.get_sampling_targets(SamplingStatisticsDocuments=[]), 501)
            refused('UnknownOperationException', lambda: xray.get_service_graph(StartTime=start, EndTime=end), 501)
            refused('UnknownOperationException', lambda: xray.get_trace_graph(TraceIds=[trace]), 501)

            # IAM is evaluated before anything is disclosed or stored.
            nobody = team.client('xray', principal(team, 'xray-nobody', [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]))
            refused('AccessDeniedException', lambda: nobody.put_trace_segments(TraceSegmentDocuments=['{']), 403)
            refused('AccessDeniedException', lambda: nobody.batch_get_traces(TraceIds=[trace]), 403)
            refused('AccessDeniedException', lambda: nobody.batch_get_traces(TraceIds=[missing]), 403)
            refused('AccessDeniedException', lambda: nobody.get_trace_summaries(StartTime=start, EndTime=end), 403)
            refused('AccessDeniedException', lambda: nobody.get_sampling_rules(), 403)
            reader = team.client('xray', principal(team, 'xray-reader', [
                {'Effect': 'Allow', 'Action': 'xray:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'xray:PutTraceSegments', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': ['xray:UpdateSamplingRule', 'xray:DeleteSamplingRule'], 'Resource': default_arn}]))
            denied_trace = trace_id(now - 30)
            refused('AccessDeniedException', lambda: reader.put_trace_segments(TraceSegmentDocuments=[segment(denied_trace, 'aaaaaaaaaaaaaaaa', now - 30)]), 403)
            assert reader.batch_get_traces(TraceIds=[trace, denied_trace])['UnprocessedTraceIds'] == [denied_trace]
            refused('AccessDeniedException', lambda: reader.update_sampling_rule(SamplingRuleUpdate={'RuleARN': default_arn, 'FixedRate': 1}), 403)
            assert reader.update_sampling_rule(SamplingRuleUpdate={'RuleName': 'orders', 'FixedRate': 0.4})['SamplingRuleRecord']['SamplingRule']['FixedRate'] == 0.4
            writer = team.client('xray', principal(team, 'xray-writer', [{'Effect': 'Allow', 'Action': 'xray:PutTraceSegments', 'Resource': '*'}]))
            assert writer.put_trace_segments(TraceSegmentDocuments=[segment(denied_trace, 'aaaaaaaaaaaaaaaa', now - 30)])['UnprocessedTraceSegments'] == []
            refused('AccessDeniedException', lambda: writer.batch_get_traces(TraceIds=[denied_trace]), 403)

            # Traces and rules are stored in SQLite and survive a restart.
            team.stop()
            team.start()
            xray = team.client('xray')
            [stored] = xray.batch_get_traces(TraceIds=[trace])['Traces']
            assert [s['Document'] for s in stored['Segments']] == [root, child], stored
            assert len(summaries(xray, start, end)) == 132
            records = {r['SamplingRule']['RuleName']: r for r in xray.get_sampling_rules()['SamplingRuleRecords']}
            assert records['Default']['SamplingRule']['FixedRate'] == 0.1 and records['Default']['CreatedAt'] == default['CreatedAt'], records['Default']
            assert records['orders']['SamplingRule']['FixedRate'] == 0.4 and records['orders']['SamplingRule']['Priority'] == 5, records['orders']
            assert xray.list_tags_for_resource(ResourceARN=orders_arn)['Tags'] == [{'Key': 'env', 'Value': 'dev'}]

            assert xray.delete_sampling_rule(RuleName='orders')['SamplingRuleRecord']['SamplingRule']['RuleARN'] == orders_arn
            assert [r['SamplingRule']['RuleName'] for r in xray.get_sampling_rules()['SamplingRuleRecords']] == ['Default']
        finally:
            if team.process is not None:
                team.stop()
    print('X-Ray segment ingest with per-document refusals, in-progress replacement, trace reads, paged summaries, Region isolation, '
          'sampling rules, tags, IAM allow and deny, 501 for unbound operations, restart persistence and cleanup passed.')


if __name__ == '__main__':
    main()
