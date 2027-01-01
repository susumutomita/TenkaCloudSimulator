"""S2-08 SQS. Exercise the existing local SDK helpers, handoff and batch faults."""
from pathlib import Path
import sys
import tempfile
from urllib.request import Request

sys.path.insert(0, str(Path("test/e2e").resolve()))
from sqs import counts, error, one_message, receive
from sqs_batch_delete import Team, entry, partition, refusal, seed


def denied(team, queue, msg):
    token = team.participant("sqs-reader", [
        dict(Effect="Allow", Action="sts:GetCallerIdentity", Resource="*")])
    client = team.sdk(token=token)
    before = team.rows()
    handle = dict(QueueUrl=queue, ReceiptHandle=msg["ReceiptHandle"])
    for op, fields in [
        ("create_queue", dict(QueueName="forbidden")),
        ("list_queues", {}),
        ("get_queue_url", dict(QueueName="persistent")),
        ("get_queue_attributes", dict(QueueUrl=queue, AttributeNames=["All"])),
        ("send_message", dict(QueueUrl=queue, MessageBody="forbidden")),
        ("receive_message", dict(QueueUrl=queue)),
        ("change_message_visibility", dict(**handle, VisibilityTimeout=0)),
        ("delete_message", handle),
        ("delete_queue", dict(QueueUrl=queue)),
    ]:
        error("AccessDenied", lambda: team.call(client, op, **fields))
    refusal(team, client, "AccessDenied", 403, QueueUrl=queue, Entries=[entry("denied", msg)])
    assert before == team.rows()


def faults(team, sdk):
    # As in sqs_batch_delete.py, both a raised error and silently ignored
    # second write must roll back the first deletion and the expiry sweep.
    queue = team.call(sdk, "create_queue", QueueName="faults",
                      Attributes={"MessageRetentionPeriod": "60"})["QueueUrl"]
    expired = seed(team, sdk, queue, "fixture-expiry")
    first = seed(team, sdk, queue, "fault-first")
    second = seed(team, sdk, queue, "fault-second")
    entries = [entry("first", first), entry("second", second)]
    team.sql("UPDATE aws_sqs_messages SET sent=0 WHERE id=?", (expired["MessageId"],))
    assert len(second["MessageId"]) == 32 and all(c in "0123456789abcdef" for c in second["MessageId"])
    for action in ("RAISE(ABORT, 'private SQL diagnostic')", "RAISE(IGNORE)"):
        team.sql("CREATE TRIGGER batch_fault BEFORE DELETE ON aws_sqs_messages WHEN OLD.id='" +
                 second["MessageId"] + "' BEGIN SELECT " + action + "; END")
        try:
            refusal(team, sdk, "InternalError", 500, QueueUrl=queue, Entries=entries)
        finally:
            team.sql("DROP TRIGGER batch_fault")
    partition(team.call(sdk, "delete_message_batch", QueueUrl=queue, Entries=entries),
              ["first", "second"], [])
    assert not team.rows()["aws_sqs_messages"]
    team.call(sdk, "delete_queue", QueueUrl=queue)


def run(team):
    team.start()
    try:
        sdk = team.sdk()
        queue = team.call(sdk, "create_queue", QueueName="persistent")["QueueUrl"]
        assert team.call(sdk, "list_queues")["QueueUrls"] == [queue]
        assert team.call(sdk, "get_queue_url", QueueName="persistent")["QueueUrl"] == queue
        counts(sdk, queue, 0, 0)
        msg = seed(team, sdk, queue, "persisted-雪")
        counts(sdk, queue, 0, 1)
        denied(team, queue, msg)
        before = team.rows()
    finally:
        team.stop()
    team.start()
    try:
        sdk = team.sdk(prefixed=True)
        assert before == team.rows()
        assert receive(sdk, queue) == []
        team.call(sdk, "change_message_visibility", QueueUrl=queue,
                  ReceiptHandle=msg["ReceiptHandle"], VisibilityTimeout=0)
        redelivery = one_message(sdk, queue, msg["Body"], visibility=3600)
        assert redelivery["MessageId"] == msg["MessageId"]
        assert redelivery["ReceiptHandle"] != msg["ReceiptHandle"]
        assert redelivery["Attributes"]["ApproximateReceiveCount"] == "2"
        counts(sdk, queue, 0, 1)
        assert receive(sdk, queue) == []
        error("ReceiptHandleIsInvalid", lambda: team.call(
            sdk, "delete_message", QueueUrl=queue, ReceiptHandle=msg["ReceiptHandle"]))
        team.call(sdk, "delete_message", QueueUrl=queue, ReceiptHandle=redelivery["ReceiptHandle"])
        counts(sdk, queue, 0, 0)
        team.call(sdk, "delete_queue", QueueUrl=queue)
        faults(team, team.sdk())
        req = Request(team.endpoint + "/_simulator/v1/iam/principals/sqs-reader/policy",
                      method="DELETE", headers={"X-Simulator-Token": team.token})
        with team.opener.open(req, timeout=5) as reply:
            assert reply.status == 204 and reply.read() == b""
        assert not team.rows()["aws_sqs_queues"]
    finally:
        team.stop()
    team.start()
    try:
        assert not team.call(team.sdk(), "list_queues")["QueueUrls"]
        assert not any(team.rows().values())
        assert team.calls == team.sends == team.responses
        assert len(set(team.calls)) == 10 and team.raw_calls == team.raw_responses
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as directory:
    run(Team(Path(directory) / "sqs"))
