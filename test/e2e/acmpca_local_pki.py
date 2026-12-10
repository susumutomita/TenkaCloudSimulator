"""Drive the local AWS Private CA PKI with boto3 and verify what it signs.

One real binary, the pinned SDK and the cryptography package: a root CA signs
its own request, a subordinate CA is signed by the root, an end-entity
certificate is issued for a key generated here, and every signature, extension
and chain is checked outside the simulator. Refusals, identity policies,
Region isolation, restart persistence, revocation marks and cleanup use the
same HTTP API. No AWS account, credentials or network.
"""
import base64
from datetime import datetime, timedelta, timezone
import json
import re
import tempfile

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID
from cryptography.x509.verification import PolicyBuilder, Store, VerificationError

from aws_catalog import Team, refused

ROOT_TEMPLATE = 'arn:aws:acm-pca:::template/RootCACertificate/V1'
SUBORDINATE_TEMPLATE = 'arn:aws:acm-pca:::template/SubordinateCACertificate_PathLen0/V1'
PEM_BLOCK = re.compile(r'-----BEGIN ([A-Z0-9 ]+)-----')
RESPONSES = []


def call(client, operation, **arguments):
    response = getattr(client, operation)(**arguments)
    response.pop('ResponseMetadata', None)
    RESPONSES.append(json.dumps(response, default=str))
    return response


def certificate_of(pem):
    return x509.load_pem_x509_certificate(pem.encode())


def issue(pca, authority, request, algorithm, days, **extra):
    arn = call(pca, 'issue_certificate', CertificateAuthorityArn=authority, Csr=request, SigningAlgorithm=algorithm,
               Validity={'Value': days, 'Type': 'DAYS'}, **extra)['CertificateArn']
    issued = call(pca, 'get_certificate', CertificateAuthorityArn=authority, CertificateArn=arn)
    certificate = certificate_of(issued['Certificate'])
    assert arn == f'{authority}/certificate/{certificate.serial_number:032x}', arn
    return arn, issued['Certificate'], issued.get('CertificateChain'), certificate


def authority(pca, kind, key_algorithm, signing_algorithm, common_name):
    arn = call(pca, 'create_certificate_authority', CertificateAuthorityType=kind, CertificateAuthorityConfiguration={
        'KeyAlgorithm': key_algorithm, 'SigningAlgorithm': signing_algorithm,
        'Subject': {'CommonName': common_name, 'Organization': 'Simulator Lab', 'Country': 'JP'}})['CertificateAuthorityArn']
    described = call(pca, 'describe_certificate_authority', CertificateAuthorityArn=arn)['CertificateAuthority']
    assert described['Status'] == 'PENDING_CERTIFICATE' and described['Type'] == kind
    assert 'NotAfter' not in described and 'KeyStorageSecurityStandard' not in described
    pem = call(pca, 'get_certificate_authority_csr', CertificateAuthorityArn=arn)['Csr']
    request = x509.load_pem_x509_csr(pem.encode())
    assert request.is_signature_valid
    assert request.subject.get_attributes_for_oid(NameOID.COMMON_NAME)[0].value == common_name
    constraints = request.extensions.get_extension_for_class(x509.BasicConstraints)
    assert constraints.critical and constraints.value.ca
    return arn, pem, request


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            pca = team.client('acm-pca')
            started = datetime.now(timezone.utc)

            # A root CA signs its own request and becomes ACTIVE only by importing that certificate.
            root_arn, root_csr, root_request = authority(pca, 'ROOT', 'EC_secp384r1', 'SHA384WITHECDSA', 'Lab Root')
            assert isinstance(root_request.public_key(), ec.EllipticCurvePublicKey) and root_request.public_key().curve.name == 'secp384r1'
            refused('InvalidStateException', lambda: pca.get_certificate_authority_certificate(CertificateAuthorityArn=root_arn), 400)
            refused('InvalidStateException', lambda: pca.issue_certificate(
                CertificateAuthorityArn=root_arn, Csr=root_csr, SigningAlgorithm='SHA384WITHECDSA', Validity={'Value': 30, 'Type': 'DAYS'}), 400)
            _, root_pem, root_chain, root = issue(pca, root_arn, root_csr, 'SHA384WITHECDSA', 3650, TemplateArn=ROOT_TEMPLATE)
            assert root_chain is None, 'a self-signed root certificate has no chain'
            root.verify_directly_issued_by(root)
            assert root.public_key().public_numbers() == root_request.public_key().public_numbers()
            assert root.subject == root_request.subject == root.issuer
            constraints = root.extensions.get_extension_for_class(x509.BasicConstraints)
            usage = root.extensions.get_extension_for_class(x509.KeyUsage)
            assert constraints.critical and constraints.value.ca and constraints.value.path_length is None
            assert usage.critical and usage.value.key_cert_sign and usage.value.crl_sign and usage.value.digital_signature
            assert isinstance(root.signature_hash_algorithm, hashes.SHA384)
            assert timedelta(minutes=55) < started - root.not_valid_before_utc < timedelta(minutes=65)
            assert timedelta(days=3649, hours=23) < root.not_valid_after_utc - started < timedelta(days=3650, hours=1)
            call(pca, 'import_certificate_authority_certificate', CertificateAuthorityArn=root_arn, Certificate=root_pem)
            active = call(pca, 'describe_certificate_authority', CertificateAuthorityArn=root_arn)['CertificateAuthority']
            assert active['Status'] == 'ACTIVE' and active['Serial'] == f'{root.serial_number:032x}'
            assert active['NotBefore'] == root.not_valid_before_utc and active['NotAfter'] == root.not_valid_after_utc
            installed = call(pca, 'get_certificate_authority_certificate', CertificateAuthorityArn=root_arn)
            assert installed == {'Certificate': root_pem}

            # A subordinate CA is signed by the root and installed with the root as its chain.
            sub_arn, sub_csr, sub_request = authority(pca, 'SUBORDINATE', 'RSA_2048', 'SHA256WITHRSA', 'Lab Issuing CA')
            assert isinstance(sub_request.public_key(), rsa.RSAPublicKey) and sub_request.public_key().key_size == 2048
            refused('InvalidArgsException', lambda: pca.issue_certificate(
                CertificateAuthorityArn=sub_arn, Csr=sub_csr, SigningAlgorithm='SHA256WITHRSA', TemplateArn=ROOT_TEMPLATE,
                Validity={'Value': 30, 'Type': 'DAYS'}), 400)
            _, sub_pem, sub_chain, sub = issue(pca, root_arn, sub_csr, 'SHA384WITHECDSA', 1825, TemplateArn=SUBORDINATE_TEMPLATE)
            assert sub_chain == root_pem
            sub.verify_directly_issued_by(root)
            constraints = sub.extensions.get_extension_for_class(x509.BasicConstraints)
            assert constraints.critical and constraints.value.ca and constraints.value.path_length == 0
            assert sub.extensions.get_extension_for_class(x509.AuthorityKeyIdentifier).value.key_identifier == \
                root.extensions.get_extension_for_class(x509.SubjectKeyIdentifier).value.digest
            other_arn, other_csr, _ = authority(pca, 'ROOT', 'EC_prime256v1', 'SHA256WITHECDSA', 'Other Root')
            _, other_pem, _, _ = issue(pca, other_arn, other_csr, 'SHA256WITHECDSA', 365, TemplateArn=ROOT_TEMPLATE)
            for wrong, code in (({'Certificate': sub_pem}, 'InvalidRequestException'),
                                ({'Certificate': sub_pem, 'CertificateChain': other_pem}, 'CertificateMismatchException'),
                                ({'Certificate': other_pem, 'CertificateChain': root_pem}, 'CertificateMismatchException'),
                                ({'Certificate': sub_csr, 'CertificateChain': root_pem}, 'MalformedCertificateException')):
                refused(code, lambda: pca.import_certificate_authority_certificate(CertificateAuthorityArn=sub_arn, **wrong), 400)
            assert call(pca, 'describe_certificate_authority', CertificateAuthorityArn=sub_arn)['CertificateAuthority']['Status'] == 'PENDING_CERTIFICATE'
            call(pca, 'import_certificate_authority_certificate', CertificateAuthorityArn=sub_arn, Certificate=sub_pem, CertificateChain=root_pem)
            assert call(pca, 'get_certificate_authority_certificate', CertificateAuthorityArn=sub_arn) == {'Certificate': sub_pem, 'CertificateChain': root_pem}

            # An end-entity certificate for a key generated here chains to the root.
            key = ec.generate_private_key(ec.SECP256R1())
            leaf_csr = x509.CertificateSigningRequestBuilder().subject_name(x509.Name([
                x509.NameAttribute(NameOID.COMMON_NAME, 'svc.lab.example')])).add_extension(
                x509.SubjectAlternativeName([x509.DNSName('svc.lab.example'), x509.DNSName('alt.lab.example')]), critical=False,
            ).sign(key, hashes.SHA256()).public_bytes(serialization.Encoding.PEM).decode()
            leaf_arn, leaf_pem, leaf_chain, leaf = issue(pca, sub_arn, leaf_csr, 'SHA256WITHRSA', 30, IdempotencyToken='leaf-1')
            assert leaf_chain == sub_pem + '\n' + root_pem
            assert call(pca, 'issue_certificate', CertificateAuthorityArn=sub_arn, Csr=leaf_csr, SigningAlgorithm='SHA256WITHRSA',
                        Validity={'Value': 30, 'Type': 'DAYS'}, IdempotencyToken='leaf-1')['CertificateArn'] == leaf_arn
            refused('InvalidArgsException', lambda: pca.issue_certificate(
                CertificateAuthorityArn=sub_arn, Csr=leaf_csr, SigningAlgorithm='SHA256WITHRSA',
                Validity={'Value': 31, 'Type': 'DAYS'}, IdempotencyToken='leaf-1'), 400)
            leaf.verify_directly_issued_by(sub)
            assert leaf.public_key().public_numbers() == key.public_key().public_numbers()
            assert leaf.subject.get_attributes_for_oid(NameOID.COMMON_NAME)[0].value == 'svc.lab.example'
            names = leaf.extensions.get_extension_for_class(x509.SubjectAlternativeName).value
            assert names.get_values_for_type(x509.DNSName) == ['svc.lab.example', 'alt.lab.example']
            constraints = leaf.extensions.get_extension_for_class(x509.BasicConstraints)
            usage = leaf.extensions.get_extension_for_class(x509.KeyUsage)
            assert not constraints.critical and not constraints.value.ca
            assert usage.critical and usage.value.digital_signature and usage.value.key_encipherment and not usage.value.key_cert_sign
            assert list(leaf.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value) == [
                ExtendedKeyUsageOID.SERVER_AUTH, ExtendedKeyUsageOID.CLIENT_AUTH]
            now = datetime.now(timezone.utc)
            builder = PolicyBuilder().store(Store([root])).time(now)
            path = builder.build_server_verifier(x509.DNSName('alt.lab.example')).verify(leaf, [sub])
            assert [c.serial_number for c in path] == [leaf.serial_number, sub.serial_number, root.serial_number]
            for anchor, intermediates in (([certificate_of(other_pem)], [sub]), ([root], [])):
                try:
                    PolicyBuilder().store(Store(anchor)).time(now).build_server_verifier(x509.DNSName('alt.lab.example')).verify(leaf, intermediates)
                except VerificationError:
                    continue
                raise AssertionError('the leaf verified without its own chain')

            # Requests the local PKI cannot honor are refused and store nothing.
            body = bytearray(x509.load_pem_x509_csr(leaf_csr.encode()).public_bytes(serialization.Encoding.DER))
            body[-1] ^= 0xff
            broken = '-----BEGIN CERTIFICATE REQUEST-----\n' + base64.encodebytes(bytes(body)).decode() + '-----END CERTIFICATE REQUEST-----\n'
            for arguments, code in (
                    ({'Csr': broken}, 'MalformedCSRException'),
                    ({'Csr': leaf_csr, 'SigningAlgorithm': 'SHA256WITHECDSA'}, 'InvalidArgsException'),
                    ({'Csr': leaf_csr, 'TemplateArn': 'arn:aws:acm-pca:::template/CodeSigningCertificate/V1'}, 'InvalidArgsException'),
                    ({'Csr': leaf_csr, 'ApiPassthrough': {'Subject': {'CommonName': 'other.example'}}}, 'InvalidArgsException'),
                    ({'Csr': leaf_csr, 'ValidityNotBefore': {'Value': int(now.timestamp()), 'Type': 'ABSOLUTE'}}, 'InvalidArgsException'),
                    ({'Csr': leaf_csr, 'Validity': {'Value': 1826, 'Type': 'DAYS'}}, 'InvalidArgsException'),
                    ({'Csr': other_csr, 'TemplateArn': SUBORDINATE_TEMPLATE}, 'InvalidArgsException')):
                request = {'CertificateAuthorityArn': sub_arn, 'SigningAlgorithm': 'SHA256WITHRSA', 'Validity': {'Value': 30, 'Type': 'DAYS'}, **arguments}
                refused(code, lambda: pca.issue_certificate(**request), 400)
            for configuration in ({'KeyAlgorithm': 'ML_DSA_65', 'SigningAlgorithm': 'ML_DSA_65', 'Subject': {'CommonName': 'x'}},
                                  {'KeyAlgorithm': 'EC_prime256v1', 'SigningAlgorithm': 'SHA256WITHRSA', 'Subject': {'CommonName': 'x'}},
                                  {'KeyAlgorithm': 'EC_prime256v1', 'SigningAlgorithm': 'SHA256WITHECDSA', 'Subject': {'CommonName': 'x', 'Title': 'Dr'}}):
                refused('InvalidArgsException', lambda: pca.create_certificate_authority(
                    CertificateAuthorityType='ROOT', CertificateAuthorityConfiguration=configuration), 400)
            refused('InvalidArgsException', lambda: pca.create_certificate_authority(
                CertificateAuthorityType='ROOT', RevocationConfiguration={'CrlConfiguration': {'Enabled': True, 'S3BucketName': 'crl'}},
                CertificateAuthorityConfiguration={'KeyAlgorithm': 'EC_prime256v1', 'SigningAlgorithm': 'SHA256WITHECDSA', 'Subject': {'CommonName': 'x'}}), 400)
            assert len(call(pca, 'list_certificate_authorities')['CertificateAuthorities']) == 3
            for operation, arguments in (('list_permissions', {}), ('get_policy', {'ResourceArn': root_arn}), ('restore_certificate_authority', {}),
                                         ('describe_certificate_authority_audit_report', {'AuditReportId': '11111111-2222-3333-4444-555555555555'})):
                if 'ResourceArn' not in arguments:
                    arguments = {'CertificateAuthorityArn': root_arn, **arguments}
                refused('UnknownOperationException', lambda: getattr(pca, operation)(**arguments), 501)

            # Identity policies are evaluated on the authority ARN before anything is disclosed.
            team.control('PUT', '/_simulator/v1/iam/principals/pca-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['acm-pca:GetCertificateAuthorityCsr', 'acm-pca:GetCertificate'], 'Resource': sub_arn},
                {'Effect': 'Deny', 'Action': 'acm-pca:GetCertificateAuthorityCertificate', 'Resource': '*'}]})
            reader = team.client('acm-pca', team.control('POST', '/_simulator/v1/access', {'Principal': 'pca-reader'})['AccessToken'])
            assert call(reader, 'get_certificate_authority_csr', CertificateAuthorityArn=sub_arn)['Csr'] == sub_csr
            assert call(reader, 'get_certificate', CertificateAuthorityArn=sub_arn, CertificateArn=leaf_arn)['Certificate'] == leaf_pem
            missing = sub_arn.rsplit('/', 1)[0] + '/00000000-0000-0000-0000-000000000000'
            for denied in (lambda: reader.get_certificate_authority_csr(CertificateAuthorityArn=root_arn),
                           lambda: reader.get_certificate_authority_csr(CertificateAuthorityArn=missing),
                           lambda: reader.get_certificate_authority_certificate(CertificateAuthorityArn=sub_arn),
                           lambda: reader.get_certificate(CertificateAuthorityArn=root_arn, CertificateArn=leaf_arn),
                           lambda: reader.issue_certificate(CertificateAuthorityArn=sub_arn, Csr=leaf_csr, SigningAlgorithm='SHA256WITHRSA',
                                                            Validity={'Value': 30, 'Type': 'DAYS'}),
                           lambda: reader.revoke_certificate(CertificateAuthorityArn=sub_arn, CertificateSerial=f'{leaf.serial_number:x}',
                                                             RevocationReason='KEY_COMPROMISE'),
                           lambda: reader.update_certificate_authority(CertificateAuthorityArn=sub_arn, Status='DISABLED'),
                           lambda: reader.delete_certificate_authority(CertificateAuthorityArn=sub_arn),
                           lambda: reader.describe_certificate_authority(CertificateAuthorityArn=sub_arn)):
                refused('AccessDeniedException', denied, 403)
            refused('ResourceNotFoundException', lambda: pca.get_certificate_authority_csr(CertificateAuthorityArn=missing), 400)

            # Authorities, keys and certificates stay in the Region that created them.
            tokyo = team.client('acm-pca', region='ap-northeast-1')
            assert call(tokyo, 'list_certificate_authorities')['CertificateAuthorities'] == []
            refused('ResourceNotFoundException', lambda: tokyo.get_certificate_authority_csr(CertificateAuthorityArn=sub_arn), 400)
            refused('ResourceNotFoundException', lambda: tokyo.get_certificate(CertificateAuthorityArn=sub_arn, CertificateArn=leaf_arn), 400)

            # Revocation is a local mark: recorded once, never published.
            serial = ':'.join(re.findall('..', f'{leaf.serial_number:032x}'))
            call(pca, 'revoke_certificate', CertificateAuthorityArn=sub_arn, CertificateSerial=serial, RevocationReason='KEY_COMPROMISE')
            refused('RequestAlreadyProcessedException', lambda: pca.revoke_certificate(
                CertificateAuthorityArn=sub_arn, CertificateSerial=f'{leaf.serial_number:x}', RevocationReason='SUPERSEDED'), 400)
            refused('ResourceNotFoundException', lambda: pca.revoke_certificate(
                CertificateAuthorityArn=sub_arn, CertificateSerial='0a', RevocationReason='SUPERSEDED'), 400)
            refused('InvalidRequestException', lambda: pca.revoke_certificate(
                CertificateAuthorityArn=root_arn, CertificateSerial=f'{root.serial_number:x}', RevocationReason='SUPERSEDED'), 400)
            assert call(pca, 'get_certificate', CertificateAuthorityArn=sub_arn, CertificateArn=leaf_arn)['Certificate'] == leaf_pem

            # Keys, certificates and the revocation mark survive a restart.
            team.stop()
            team.start()
            pca = team.client('acm-pca')
            assert call(pca, 'get_certificate_authority_csr', CertificateAuthorityArn=sub_arn)['Csr'] == sub_csr
            assert call(pca, 'get_certificate', CertificateAuthorityArn=sub_arn, CertificateArn=leaf_arn) == {
                'Certificate': leaf_pem, 'CertificateChain': sub_pem + '\n' + root_pem}
            refused('RequestAlreadyProcessedException', lambda: pca.revoke_certificate(
                CertificateAuthorityArn=sub_arn, CertificateSerial=serial, RevocationReason='KEY_COMPROMISE'), 400)
            _, _, _, later = issue(pca, sub_arn, leaf_csr, 'SHA256WITHRSA', 7)
            later.verify_directly_issued_by(sub)
            assert later.serial_number != leaf.serial_number

            # A disabled authority stops signing; an ACTIVE one cannot be deleted.
            refused('InvalidStateException', lambda: pca.delete_certificate_authority(CertificateAuthorityArn=sub_arn), 400)
            call(pca, 'update_certificate_authority', CertificateAuthorityArn=sub_arn, Status='DISABLED')
            refused('InvalidStateException', lambda: pca.issue_certificate(
                CertificateAuthorityArn=sub_arn, Csr=leaf_csr, SigningAlgorithm='SHA256WITHRSA', Validity={'Value': 7, 'Type': 'DAYS'}), 400)
            call(pca, 'delete_certificate_authority', CertificateAuthorityArn=sub_arn)
            refused('ResourceNotFoundException', lambda: pca.get_certificate(CertificateAuthorityArn=sub_arn, CertificateArn=leaf_arn), 400)
            call(pca, 'update_certificate_authority', CertificateAuthorityArn=root_arn, Status='DISABLED')
            call(pca, 'delete_certificate_authority', CertificateAuthorityArn=root_arn)
            call(pca, 'delete_certificate_authority', CertificateAuthorityArn=other_arn)
            assert call(pca, 'list_certificate_authorities')['CertificateAuthorities'] == []

            # No response carried anything but requests and certificates.
            kinds = {kind for response in RESPONSES for kind in PEM_BLOCK.findall(response)}
            assert kinds == {'CERTIFICATE REQUEST', 'CERTIFICATE'}, kinds
            assert not any('PRIVATE' in response for response in RESPONSES)
        finally:
            if team.process is not None:
                team.stop()
    print('Private CA root, subordinate and end-entity issuance, external chain verification, refusals, identity policies, '
          'Region isolation, restart persistence, revocation marks and cleanup passed.')


if __name__ == '__main__':
    main()
