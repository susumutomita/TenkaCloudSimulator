"""Validate the reviewed CreateStack TemplateURL and SQS RedrivePolicy additions of #1086."""

TEMPLATE_URL = {
    'type': 'string',
    'description': 'CloudFormation CreateStack: send instead of TemplateBody. Accepts only the TemplateUrl that '
                   'CreateCloudFormationTemplate of the local Serverless Application Repository returned, until it expires.',
}
REDRIVE_POLICY = {
    'type': 'string',
    'description': 'JSON text with deadLetterTargetArn (an existing Standard queue of this Region) and '
                   'maxReceiveCount (1 to 1000; default 10).',
}


def project_template_url_and_redrive_policy(spec):
    """Check these additions exactly, then remove only them from the caller's private copy."""
    form = spec['paths']['/']['post']['requestBody']['content']['application/x-www-form-urlencoded']
    assert form['schema']['properties'].pop('TemplateURL', None) == TEMPLATE_URL, 'CreateStack TemplateURL reference changed'
    schemas = spec['components']['schemas']
    assert schemas['SQSQueueConfiguration']['properties'].pop('RedrivePolicy', None) == REDRIVE_POLICY, 'SQS RedrivePolicy reference changed'
    names = schemas['SQSGetQueueAttributesRequest']['properties']['AttributeNames']['items']['enum']
    assert names.count('RedrivePolicy') == 1, 'SQS RedrivePolicy attribute name changed'
    names.remove('RedrivePolicy')
