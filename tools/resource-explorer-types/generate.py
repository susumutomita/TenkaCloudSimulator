"""Refresh internal/aws/catalog/resource_arn_formats.txt from the AWS service authorization reference.

Run without arguments from the repository root when AWS publishes new resource types:
  python3 tools/resource-explorer-types/generate.py

The file holds the ARN formats of every resource in
https://servicereference.us-east-1.amazonaws.com/v1/<service>/<service>.json, for every AWS service
and independently of what the simulator implements. resource_explorer.go matches the ARN templates
of the catalog specifications against it at run time, so a new resource kind needs no change here.
"""
import concurrent.futures, datetime, json, re, urllib.request

BASE = 'https://servicereference.us-east-1.amazonaws.com/'


def fetch(url):
    with urllib.request.urlopen(url, timeout=60) as response:
        return json.load(response)


shapes = set()
with concurrent.futures.ThreadPoolExecutor(8) as pool:
    for reference in pool.map(fetch, [entry['url'] for entry in fetch(BASE)]):
        for resource in reference.get('Resources', []):
            for arn in resource.get('ARNFormats', []):
                parts = re.sub(r'\$\{[^}]*\}', '*', arn).split(':', 5)
                # A service also lists resources of other services that its actions accept.
                if len(parts) == 6 and parts[2] == reference['Name']:
                    shapes.add(parts[2] + ':' + parts[5])
header = f'''# Resource ARN formats of the AWS service authorization reference ({BASE}),
# as service:resource with every placeholder as *. Retrieved {datetime.date.today()} by
# tools/resource-explorer-types/generate.py; do not edit.
'''
with open('internal/aws/catalog/resource_arn_formats.txt', 'w', encoding='ascii') as out:
    out.write(header + ''.join(shape + '\n' for shape in sorted(shapes)))
print(len(shapes), 'formats')
