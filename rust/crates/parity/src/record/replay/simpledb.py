"""S2-09. Real SimpleDB SigV2 SDK requests against two local CLI databases."""
from contextlib import closing
from pathlib import Path
import sys
import tempfile

sys.path.insert(0, str(Path("test/factory/testdata/simpledb").resolve()))
from sdk_wire import client_for, preflight

boto, config, *_ = preflight()
sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused
from dynamodb import table

DOMAIN = "parity-simpledb"
ITEM = {"DomainName": DOMAIN, "ItemName": "test-01"}
QUERY = "select * from `parity-simpledb` where shade = 'blue'"
ATTR = {"Name": "shade", "Value": "blue"}


def setup(team, label):
    with closing(client_for(boto, config, team.endpoint, team.token)) as sdk:
        sdk.create_domain(DomainName=DOMAIN)
        sdk.put_attributes(**ITEM, Attributes=[ATTR, {"Name": "team", "Value": label}],
                           Expected={"Name": "team", "Exists": False})
        refused("ConditionalCheckFailed", lambda: sdk.put_attributes(
            **ITEM, Attributes=[ATTR], Expected={"Name": "team", "Value": "other"}), 409)
        check(sdk, label)
    team.control("PUT", "/_simulator/v1/iam/principals/parity-reader/policy", {
        "Version": "2012-10-17", "Statement": [
            {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
    token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-reader"})["AccessToken"]
    # The existing DynamoDB lifecycle only creates tables as operator. Use the
    # same restricted identity for its missing refusal, with the same schema.
    with closing(team.client("dynamodb", token, config=config(proxies={}))) as ddb:
        refused("AccessDeniedException", lambda: ddb.create_table(**table("ddb-acceptance")), 403)
    with closing(client_for(boto, config, team.endpoint, token)) as sdk:
        for op, params in [
            (sdk.create_domain, {"DomainName": "refused-domain"}),
            (sdk.list_domains, {}),
            (sdk.domain_metadata, {"DomainName": DOMAIN}),
            (sdk.get_attributes, ITEM),
            (sdk.select, {"SelectExpression": QUERY}),
            (sdk.put_attributes, {**ITEM, "Attributes": [ATTR]}),
            (sdk.delete_attributes, ITEM),
            (sdk.delete_domain, {"DomainName": DOMAIN}),
        ]:
            refused("AccessDenied", lambda: op(**params), 403)


def check(sdk, label):
    assert sdk.list_domains()["DomainNames"] == [DOMAIN]
    stats = sdk.domain_metadata(DomainName=DOMAIN)
    assert stats["ItemCount"] == 1 and stats["AttributeValueCount"] == 2
    attrs = [ATTR, {"Name": "team", "Value": label}]
    assert sdk.get_attributes(**ITEM, ConsistentRead=True)["Attributes"] == attrs
    assert sdk.select(SelectExpression=QUERY)["Items"] == [
        {"Name": ITEM["ItemName"], "Attributes": attrs}]


def cleanup(team, label):
    with closing(client_for(boto, config, team.endpoint, team.token)) as sdk:
        check(sdk, label)
        sdk.delete_attributes(**ITEM, Attributes=[ATTR], Expected=ATTR)
        assert not sdk.select(SelectExpression=QUERY).get("Items")
        sdk.delete_domain(DomainName=DOMAIN)
        refused("NoSuchDomain", lambda: sdk.domain_metadata(DomainName=DOMAIN), 400)
        assert not sdk.list_domains().get("DomainNames")
    team.control("DELETE", "/_simulator/v1/iam/principals/parity-reader/policy")


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    teams = [(Team(a), "A<&>"), (Team(b), "B-日本語")]
    for phase in (setup, cleanup):
        for team, label in teams:
            team.start()
            try:
                phase(team, label)
            finally:
                team.stop()
