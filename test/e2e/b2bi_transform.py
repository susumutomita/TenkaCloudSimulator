"""Transform three X12 850 purchase orders through the real binary, with S3 readback and a restart.

Run by hand: it is not part of test/e2e/check.py or CI.
"""
import json
import tempfile

from botocore.config import Config
from aws_catalog import Team, refused

S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required',
            s3={'addressing_style': 'path'})
TEMPLATE = ("ISA*00*          *00*          *ZZ*SENDER         *ZZ*RECEIVER       *230101*1200*U*00401*000000001*0*P*>~\n"
            "GS*PO*SENDER*RECEIVER*20230101*1200*1*X*004010~\nST*850*0001~\nBEG*00*SA*{po}**{date}~\nN1*ST*{name}~\n"
            "N3*{street}~\nN4*ANYTOWN*NY*12345*US~\nPO1*1*{qty}*EA*25.00**BP*{sku}*VN*WIDGET-A~\nPID*F****{desc}~\n"
            "SE*8*0001~\nGE*1*1~\nIEA*1*000000001~\n")
ORDERS = [dict(po='PO1001', date='20240229', name='ACME', street='1 A ST', qty='3', sku='SKU-A', desc='ALPHA'),
          dict(po='PO2002', date='20251231', name='GLOBEX', street='2 B ST', qty='7000', sku='SKU-B', desc='BETA'),
          dict(po='PO3003', date='20260101', name='INITECH', street='3 C ST', qty='1', sku='SKU-C', desc='GAMMA')]


def main():
    with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
        team, other = Team(a), Team(b)
        team.start()
        other.start()
        try:
            b2bi, s3 = team.client('b2bi'), team.client('s3', config=S3)
            s3.create_bucket(Bucket='inbox')
            s3.create_bucket(Bucket='outbox')
            tid = b2bi.create_transformer(name='po', fileFormat='JSON',
                ediType={'x12Details': {'transactionSet': 'X12_850', 'version': 'VERSION_4010'}},
                mapping={'templateLanguage': 'JSONATA', 'template': '{}'})['transformerId']
            jobs = []
            for i, order in enumerate(ORDERS):
                s3.put_object(Bucket='inbox', Key=f'in/{i}.edi', Body=TEMPLATE.format(**order).encode())
                job = b2bi.start_transformer_job(transformerId=tid, inputFile={'bucketName': 'inbox', 'key': f'in/{i}.edi'},
                                                 outputLocation={'bucketName': 'outbox', 'key': 'out/'})['transformerJobId']
                jobs.append(job)

            def verify(client_b2bi, client_s3):
                for job, order in zip(jobs, ORDERS):
                    got = client_b2bi.get_transformer_job(transformerId=tid, transformerJobId=job)
                    assert got['status'] == 'succeeded', got
                    [file] = got['outputFiles']
                    body = json.loads(client_s3.get_object(Bucket=file['bucketName'], Key=file['key'])['Body'].read())['purchaseOrder']
                    assert body['poNumber'] == order['po'] and body['lineItems'][0]['quantity'] == order['qty'], body
                    assert body['shipTo']['name'] == order['name'] and body['lineItems'][0]['productId'] == order['sku'], body
            verify(b2bi, s3)
            s3.put_object(Bucket='inbox', Key='in/bad.edi', Body=b'not edi')
            bad = b2bi.start_transformer_job(transformerId=tid, inputFile={'bucketName': 'inbox', 'key': 'in/bad.edi'},
                                             outputLocation={'bucketName': 'outbox', 'key': 'out/'})['transformerJobId']
            assert b2bi.get_transformer_job(transformerId=tid, transformerJobId=bad)['status'] == 'failed'
            refused('ValidationException', lambda: b2bi.start_transformer_job(transformerId=tid,
                inputFile={'bucketName': 'inbox', 'key': 'in/missing.edi'}, outputLocation={'bucketName': 'outbox', 'key': ''}), 400)
            team.stop()
            team.start()
            b2bi, s3 = team.client('b2bi'), team.client('s3', config=S3)
            verify(b2bi, s3)
            # The other team has its own database, token and Region state.
            refused('ResourceNotFoundException', lambda: other.client('b2bi').get_transformer_job(transformerId=tid, transformerJobId=jobs[0]), 400)
        finally:
            for t in (team, other):
                if t.process:
                    t.stop()
    print('Three X12 850 orders, a failed job, S3 readback, restart and team isolation passed.')


if __name__ == '__main__':
    main()
