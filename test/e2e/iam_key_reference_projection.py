"""Validate the reviewed IAM access-key metadata layer before historical projections."""
import hashlib
import json


ACTIONS = ('CreateUser', 'ListUsers', 'CreateAccessKey', 'ListAccessKeys', 'UpdateAccessKey')
EXAMPLES = ACTIONS[:-1]
MEDIA = 'application/x-www-form-urlencoded'
IAM_PATH = '/_simulator/providers/aws/'
OLD_LIMIT = 'No STS, users/groups, boundaries'
NEW_LIMIT = 'No STS on this IAM operation path, groups, boundaries'
DESCRIPTION_SUFFIX = (
    '\n\nLocal IAM users and access-key metadata use the same saved state as the console. '
    'CreateAccessKey returns no signing secret; the resulting ID cannot authenticate. '
    'ListAccessKeys requires an explicit UserName. Use UpdateAccessKey with the owning '
    'UserName, a saved AccessKeyId and Active or Inactive.'
)
# Ordered semantic diff of the four reviewed form additions in #892 (3420d7e).
APPENDIX_SHA256 = '7fd633e868bf7f7f938ae746a4cba146ebae18e9bc1d9a90e877ef4e34f6f861'


def project_iam_key_metadata(spec):
    """Validate before touching the caller's private copy, then remove only this layer."""
    root = spec['paths']['/']['post']['requestBody']['content'][MEDIA]
    endpoint = spec['paths'][IAM_PATH]['post']
    native = endpoint['requestBody']['content'][MEDIA]
    actions = root['schema']['properties']['Action']['enum']
    branches = native['schema']['oneOf']
    titles = [entry.get('title') for entry in branches]
    assert actions[-len(ACTIONS):] == list(ACTIONS) and all(actions.count(name) == 1 for name in ACTIONS), 'IAM key Query actions changed'
    assert titles[-len(ACTIONS):] == list(ACTIONS) and all(titles.count(name) == 1 for name in ACTIONS), 'IAM key native templates changed'
    assert list(root['examples'])[-len(EXAMPLES):] == list(EXAMPLES), 'IAM key Query examples changed'
    assert list(native['examples'])[-len(EXAMPLES):] == list(EXAMPLES), 'IAM key native examples changed'
    appendix = [list(ACTIONS), [(name, root['examples'][name]) for name in EXAMPLES],
                branches[-len(ACTIONS):], [(name, native['examples'][name]) for name in EXAMPLES]]
    raw = json.dumps(appendix, sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()
    assert hashlib.sha256(raw).hexdigest() == APPENDIX_SHA256, 'IAM key reference appendix changed'
    description = endpoint['description']
    assert description.endswith(DESCRIPTION_SUFFIX) and description.count(NEW_LIMIT) == 1, 'IAM key reference description changed'
    assert OLD_LIMIT not in description, 'IAM key reference has contradictory capability bounds'

    del actions[-len(ACTIONS):]
    del branches[-len(ACTIONS):]
    for key in EXAMPLES:
        del root['examples'][key]
        del native['examples'][key]
    endpoint['description'] = description.removesuffix(DESCRIPTION_SUFFIX).replace(NEW_LIMIT, OLD_LIMIT, 1)
