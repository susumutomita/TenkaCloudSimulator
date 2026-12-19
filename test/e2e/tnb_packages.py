"""Telco Network Builder CSAR packages built at run time for the e2e checks.

A function package carries a VNFD with one tosca.nodes.AWS.VNF node and a Helm
chart directory; a network package carries an NSD that names that VNFD. The
descriptor IDs are random per run so the archives never repeat across runs.
"""
import io
import uuid
import zipfile


def vnfd_text(vnfd_id):
    return f'''tosca_definitions_version: tnb_simple_yaml_1_0
topology_template:
  inputs:
    replicas:
      type: String
      default: 2
  node_templates:
    SampleVNF:
      type: tosca.nodes.AWS.VNF
      properties:
        descriptor_id: "{vnfd_id}"
        descriptor_version: "1.0.0"
        descriptor_name: "Fixture VNF"
        provider: "Operator"
      requirements:
        helm: SampleHelm
    SampleHelm:
      type: tosca.nodes.AWS.Artifacts.Helm
      properties:
        implementation: "./vnf-helm"
'''


def nsd_text(nsd_id, vnfd_id):
    return f'''tosca_definitions_version: tnb_simple_yaml_1_0
vnfds:
  - descriptor_id: "{vnfd_id}"
    namespace: "core"
topology_template:
  node_templates:
    SampleNS:
      type: tosca.nodes.AWS.NS
      properties:
        descriptor_id: "{nsd_id}"
        descriptor_version: "1.0.0"
        descriptor_name: "Fixture NS"
    SampleVPC:
      type: tosca.nodes.AWS.Networking.VPC
      properties:
        cidr_block: "10.0.0.0/24"
'''


def archive(files):
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, 'w') as handle:
        for name, text in files.items():
            handle.writestr(name, text)
    return buffer.getvalue()


def fixture_values():
    vnfd_id, nsd_id = str(uuid.uuid4()), str(uuid.uuid4())
    vnfd, nsd = vnfd_text(vnfd_id), nsd_text(nsd_id, vnfd_id)
    return {
        'vnfd_id': vnfd_id, 'nsd_id': nsd_id, 'vnfd_text': vnfd, 'nsd_text': nsd,
        'function_zip': archive({'TOSCA-Metadata/TOSCA.meta': 'TOSCA-Meta-File-Version: 1.0\nEntry-Definitions: Definitions/vnfd.yaml\n',
                                 'Definitions/vnfd.yaml': vnfd, 'vnf-helm/Chart.yaml': 'name: fixture\n'}),
        'network_zip': archive({'nsd.yaml': nsd}),
        'vnfd_bytes': vnfd.encode(), 'nsd_bytes': nsd.encode(),
        'not_a_zip': b'not a zip archive',
    }
