"""Verify custom lens reattachment through the SDK and a real CLI restart."""
import json
from pathlib import Path
import sqlite3
import tempfile

from aws_catalog import Team, refused


def detached_count(database, workload_arn):
    with sqlite3.connect(database.as_uri() + '?mode=ro', uri=True) as db:
        return db.execute('SELECT count(*) FROM aws_wa_detached_reviews WHERE workload=?',
                          (workload_arn,)).fetchone()[0]


def main():
    fixture = json.loads(Path(__file__).with_name('catalog_fixtures').joinpath('wellarchitected.json').read_text())
    document = next(step['args']['JSONString'] for step in fixture['steps'] if step['op'] == 'import_lens')
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('wellarchitected')
            arn = sdk.import_lens(JSONString=document)['LensArn']
            sdk.create_lens_version(LensAlias=arn, LensVersion='v1')
            inputs = dict(Description='Review reattachment', Environment='PREPRODUCTION',
                          AwsRegions=['us-east-1'], Lenses=[arn])
            original = sdk.create_workload(WorkloadName='Original', **inputs)
            workload, workload_arn = original['WorkloadId'], original['WorkloadArn']
            other = sdk.create_workload(WorkloadName='Separate', **inputs)['WorkloadId']
            answer_key = dict(WorkloadId=workload, LensAlias=arn, QuestionId='inspections')
            sdk.update_answer(**answer_key, SelectedChoices=['checks_no'], Notes='At milestone')
            milestone = sdk.create_milestone(WorkloadId=workload, MilestoneName='Initial audit')['MilestoneNumber']
            sdk.update_answer(**answer_key, SelectedChoices=['schedule'], Notes='Latest answer')
            answer = sdk.get_answer(**answer_key)['Answer']
            review = sdk.get_lens_review(WorkloadId=workload, LensAlias=arn)['LensReview']
            sdk.disassociate_lenses(WorkloadId=workload, LensAliases=[arn])
            assert sdk.list_lens_reviews(WorkloadId=workload)['LensReviewSummaries'] == []
            assert not sdk.get_workload(WorkloadId=workload)['Workload'].get('RiskCounts')
            refused('ResourceNotFoundException', lambda: sdk.get_answer(**answer_key), 404)
            team.stop()
            team.start()
            sdk = team.client('wellarchitected')
            sdk.associate_lenses(WorkloadId=workload, LensAliases=[arn])
            assert sdk.get_answer(**answer_key)['Answer'] == answer, 'current answer not restored'
            assert sdk.get_lens_review(WorkloadId=workload, LensAlias=arn)['LensReview'] == review
            assert sdk.get_workload(WorkloadId=workload)['Workload']['RiskCounts'] == review['RiskCounts']
            history = sdk.get_answer(**answer_key, MilestoneNumber=milestone)['Answer']
            assert history['Notes'] == 'At milestone' and history['Risk'] == 'HIGH'
            separate = sdk.get_answer(**(answer_key | {'WorkloadId': other}))['Answer']
            assert separate['Risk'] == 'UNANSWERED' and not separate.get('Notes')
            sdk.disassociate_lenses(WorkloadId=workload, LensAliases=[arn])
            assert detached_count(team.database, workload_arn) == 1
            sdk.delete_workload(WorkloadId=workload)
            assert detached_count(team.database, workload_arn) == 0
            sdk.disassociate_lenses(WorkloadId=other, LensAliases=[arn])
            sdk.delete_lens(LensAlias=arn, LensStatus='ALL')
            sdk.delete_workload(WorkloadId=other)
        finally:
            if team.process is not None:
                team.stop()
        with sqlite3.connect(team.database) as db:
            assert db.execute('SELECT count(*) FROM aws_wa_detached_reviews').fetchone() == (0,)
    print('Reattach after restart: current answer and risk restored; milestone, isolation and cleanup verified.')


if __name__ == '__main__':
    main()
