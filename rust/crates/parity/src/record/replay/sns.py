"""S2-08. Official SDK subscription readback, publication and local SQS handoff."""
from contextlib import closing
import json
import os
from pathlib import Path
import sys
import tempfile

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused
from sns_subscription_readback import check_sdk

os.environ["NO_PROXY"] = os.environ["no_proxy"] = "127.0.0.1"
NAME = "native-fanout"
SUBJECT = "local publication"
MESSAGE = "日本語 <message>"


def denied(team, topic, sub, endpoint, policy):
    team.control("PUT", "/_simulator/v1/iam/principals/sns-reader/policy", {
        "Version": "2012-10-17", "Statement": [
            {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
    token = team.control("POST", "/_simulator/v1/access", {"Principal": "sns-reader"})["AccessToken"]
    with closing(team.client("sns", token)) as sdk:
        for op, fields in [
            (sdk.create_topic, dict(Name="forbidden")),
            (sdk.list_topics, {}),
            (sdk.get_topic_attributes, dict(TopicArn=topic)),
            (sdk.set_topic_attributes, dict(TopicArn=topic, AttributeName="Policy", AttributeValue=policy)),
            (sdk.list_subscriptions, {}),
            (sdk.list_subscriptions_by_topic, dict(TopicArn=topic)),
            (sdk.subscribe, dict(TopicArn=topic, Protocol="sqs", Endpoint=endpoint)),
            (sdk.get_subscription_attributes, dict(SubscriptionArn=sub)),
            (sdk.publish, dict(TopicArn=topic, Message="denied")),
            (sdk.unsubscribe, dict(SubscriptionArn=sub)),
            (sdk.delete_topic, dict(TopicArn=topic)),
        ]:
            refused("AuthorizationError", lambda: op(**fields), 403)


def check(sns, topic, sub, endpoint):
    assert sns.list_topics()["Topics"] == [{"TopicArn": topic}]
    assert sns.get_topic_attributes(TopicArn=topic)["Attributes"]["TopicArn"] == topic
    all_subs = sns.list_subscriptions()["Subscriptions"]
    assert len(all_subs) == 1 and all_subs[0]["SubscriptionArn"] == sub
    assert sns.list_subscriptions_by_topic(TopicArn=topic)["Subscriptions"] == all_subs
    attrs = sns.get_subscription_attributes(SubscriptionArn=sub)["Attributes"]
    assert attrs["TopicArn"] == topic and attrs["Endpoint"] == endpoint and attrs["Protocol"] == "sqs"


def run(team):
    team.start()
    try:
        check_sdk(team.endpoint, team.token)
        with closing(team.client("sns")) as sns, closing(team.client("sqs")) as sqs:
            queue = sqs.create_queue(QueueName="delivery")["QueueUrl"]
            endpoint = sqs.get_queue_attributes(QueueUrl=queue, AttributeNames=["QueueArn"])["Attributes"]["QueueArn"]
            topic = sns.create_topic(Name=NAME)["TopicArn"]
            policy = json.dumps({"Version": "2012-10-17", "Statement": [{
                "Effect": "Allow", "Principal": {"Service": "codestar-notifications.amazonaws.com"},
                "Action": "SNS:Publish", "Resource": topic}]})
            sns.set_topic_attributes(TopicArn=topic, AttributeName="Policy", AttributeValue=policy)
            sub = sns.subscribe(TopicArn=topic, Protocol="sqs", Endpoint=endpoint)["SubscriptionArn"]
            assert sns.subscribe(TopicArn=topic, Protocol="sqs", Endpoint=endpoint)["SubscriptionArn"] == sub
            check(sns, topic, sub, endpoint)
            denied(team, topic, sub, endpoint, policy)
            published = sns.publish(TopicArn=topic, Message=MESSAGE, Subject=SUBJECT)["MessageId"]
    finally:
        team.stop()
    team.start()
    try:
        with closing(team.client("sns")) as sns, closing(team.client("sqs")) as sqs:
            check(sns, topic, sub, endpoint)
            msg, = sqs.receive_message(QueueUrl=queue, VisibilityTimeout=300)["Messages"]
            payload = json.loads(msg["Body"])
            assert payload == dict(Type="Notification", TopicArn=topic, MessageId=published,
                                   Message=MESSAGE, Subject=SUBJECT, Timestamp=payload["Timestamp"])
            assert msg["MessageId"] != published
            sqs.delete_message(QueueUrl=queue, ReceiptHandle=msg["ReceiptHandle"])
            assert not sqs.receive_message(QueueUrl=queue, VisibilityTimeout=300).get("Messages")
            sns.unsubscribe(SubscriptionArn=sub)
            assert not sns.list_subscriptions()["Subscriptions"]
            sns.delete_topic(TopicArn=topic)
            assert not sns.list_topics()["Topics"]
            sqs.delete_queue(QueueUrl=queue)
            team.control("DELETE", "/_simulator/v1/iam/principals/sns-reader/policy")
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as directory:
    run(Team(directory))
