"""Drive ACM certificates with boto3 against the real binary and verify them outside the simulator.

A local Private CA root signs a private certificate requested through ACM,
GetCertificate and ExportCertificate return it, and the exported key is
decrypted with the cryptography package and OpenSSL. RenewCertificate re-signs
the exported certificate with a new key and RevokeCertificate revokes another. Imports, refusals,
identity policies, restart persistence and cleanup use the same HTTP API.
No AWS account, credentials or network.
"""
from datetime import datetime, timezone
import json
import subprocess
import tempfile

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID
from datetime import timedelta

from aws_catalog import Team, refused

ROOT_TEMPLATE = 'arn:aws:acm-pca:::template/RootCACertificate/V1'


def fixture_values():
    """A self-signed certificate valid for a century and its fresh private key, made for one fixture run."""
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, 'imported.fixture.example')])
    certificate = x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key()).serial_number(0x1234) \
        .not_valid_before(datetime.now(timezone.utc) - timedelta(days=1)).not_valid_after(datetime.now(timezone.utc) + timedelta(days=36500)) \
        .add_extension(x509.SubjectAlternativeName([x509.DNSName('imported.fixture.example')]), critical=False).sign(key, hashes.SHA256())
    return {'importCertificate': certificate.public_bytes(serialization.Encoding.PEM).decode(),
            'importKey': key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()).decode()}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            pca, acm = team.client('acm-pca'), team.client('acm')
            root = pca.create_certificate_authority(CertificateAuthorityType='ROOT', CertificateAuthorityConfiguration={
                'KeyAlgorithm': 'EC_prime256v1', 'SigningAlgorithm': 'SHA256WITHECDSA', 'Subject': {'CommonName': 'Lab Root'}})['CertificateAuthorityArn']
            csr = pca.get_certificate_authority_csr(CertificateAuthorityArn=root)['Csr']
            issued = pca.issue_certificate(CertificateAuthorityArn=root, Csr=csr, SigningAlgorithm='SHA256WITHECDSA', TemplateArn=ROOT_TEMPLATE,
                                           Validity={'Value': 3650, 'Type': 'DAYS'})['CertificateArn']
            root_pem = pca.get_certificate(CertificateAuthorityArn=root, CertificateArn=issued)['Certificate']
            pca.import_certificate_authority_certificate(CertificateAuthorityArn=root, Certificate=root_pem)
            root_cert = x509.load_pem_x509_certificate(root_pem.encode())

            # A public request without DNS validation has nothing to issue it.
            public = acm.request_certificate(DomainName='public.lab.example')['CertificateArn']
            assert acm.describe_certificate(CertificateArn=public)['Certificate']['Status'] == 'PENDING_VALIDATION'
            refused('RequestInProgressException', lambda: acm.get_certificate(CertificateArn=public), 400)
            refused('RequestInProgressException', lambda: acm.export_certificate(CertificateArn=public, Passphrase=b'passphrase'), 400)

            # A private certificate is signed by the local authority and verified outside.
            arn = acm.request_certificate(DomainName='svc.lab.example', SubjectAlternativeNames=['alt.lab.example'],
                                          CertificateAuthorityArn=root, KeyAlgorithm='EC_secp384r1')['CertificateArn']
            detail = acm.describe_certificate(CertificateArn=arn)['Certificate']
            assert detail['Status'] == 'ISSUED' and detail['Type'] == 'PRIVATE' and detail['CertificateAuthorityArn'] == root
            got = acm.get_certificate(CertificateArn=arn)
            leaf = x509.load_pem_x509_certificate(got['Certificate'].encode())
            leaf.verify_directly_issued_by(root_cert)
            assert got['CertificateChain'] == root_pem + '\n' and got['Certificate'].endswith('-----END CERTIFICATE-----\n')
            assert leaf.public_key().curve.name == 'secp384r1'
            assert leaf.extensions.get_extension_for_class(x509.SubjectAlternativeName).value.get_values_for_type(x509.DNSName) == [
                'svc.lab.example', 'alt.lab.example']

            # The exported key is encrypted; OpenSSL and cryptography decrypt it only with the passphrase.
            exported = acm.export_certificate(CertificateArn=arn, Passphrase=b'correct horse')
            assert exported['PrivateKey'].startswith('-----BEGIN ENCRYPTED PRIVATE KEY-----') and exported['PrivateKey'].endswith('-----\n')
            key = serialization.load_pem_private_key(exported['PrivateKey'].encode(), b'correct horse')
            assert key.public_key().public_numbers() == leaf.public_key().public_numbers()
            try:
                serialization.load_pem_private_key(exported['PrivateKey'].encode(), b'wrong horse')
            except ValueError:
                pass
            else:
                raise AssertionError('a wrong passphrase decrypted the key')
            plain = subprocess.run(['openssl', 'pkcs8', '-in', '/dev/stdin', '-passin', 'pass:correct horse'], input=exported['PrivateKey'],
                                   capture_output=True, text=True, check=True).stdout
            assert plain.startswith('-----BEGIN PRIVATE KEY-----')
            assert subprocess.run(['openssl', 'pkcs8', '-in', '/dev/stdin', '-passin', 'pass:wrong horse'], input=exported['PrivateKey'],
                                  capture_output=True, text=True).returncode != 0
            assert 'BEGIN PRIVATE KEY' not in json.dumps(exported)
            # The export guide concatenates the three PEM values; each must end in a newline.
            with tempfile.NamedTemporaryFile('w', suffix='.pem') as combined:
                combined.write(exported['Certificate'] + exported['CertificateChain'] + exported['PrivateKey'])
                combined.flush()
                listing = subprocess.run(['openssl', 'storeutl', '-noout', '-certs', '-passin', 'pass:correct horse', combined.name], capture_output=True, text=True)
                assert listing.stdout.count('Total found: 2') == 1, listing.stdout + listing.stderr
            refused('ValidationException', lambda: acm.export_certificate(CertificateArn=arn, Passphrase=b'bad#passphrase'), 400)

            # Import: key, certificate and chain are parsed; a mismatched key is refused.
            ca_key = ec.generate_private_key(ec.SECP256R1())
            ca_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, 'Import Root')])
            now = datetime.now(timezone.utc)
            ca = x509.CertificateBuilder().subject_name(ca_name).issuer_name(ca_name).public_key(ca_key.public_key()).serial_number(1) \
                .not_valid_before(now - timedelta(hours=1)).not_valid_after(now + timedelta(days=30)) \
                .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True).sign(ca_key, hashes.SHA256())
            leaf_key = ec.generate_private_key(ec.SECP256R1())
            imported = x509.CertificateBuilder().subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, 'imported.lab.example')])) \
                .issuer_name(ca_name).public_key(leaf_key.public_key()).serial_number(2) \
                .not_valid_before(now - timedelta(hours=1)).not_valid_after(now + timedelta(days=10)) \
                .add_extension(x509.SubjectAlternativeName([x509.DNSName('imported.lab.example')]), critical=False).sign(ca_key, hashes.SHA256())
            pem = lambda c: c.public_bytes(serialization.Encoding.PEM)
            key_pem = lambda k: k.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption())
            other_key = ec.generate_private_key(ec.SECP256R1())
            refused('InvalidParameterException', lambda: acm.import_certificate(Certificate=pem(imported), PrivateKey=key_pem(other_key)), 400)
            imported_arn = acm.import_certificate(Certificate=pem(imported), PrivateKey=key_pem(leaf_key), CertificateChain=pem(ca),
                                                  Tags=[{'Key': 'team', 'Value': 'a'}])['CertificateArn']
            described = acm.describe_certificate(CertificateArn=imported_arn)['Certificate']
            assert described['Type'] == 'IMPORTED' and described['Status'] == 'ISSUED' and described['DomainName'] == 'imported.lab.example'
            assert acm.get_certificate(CertificateArn=imported_arn)['Certificate'].strip() == pem(imported).decode().strip()
            refused('ValidationException', lambda: acm.export_certificate(CertificateArn=imported_arn, Passphrase=b'passphrase'), 400)
            acm.remove_tags_from_certificate(CertificateArn=imported_arn, Tags=[{'Key': 'team'}])
            assert acm.list_tags_for_certificate(CertificateArn=imported_arn)['Tags'] == []
            refused('UnknownOperationException', lambda: acm.resend_validation_email(CertificateArn=public, Domain='public.lab.example',
                                                                                     ValidationDomain='lab.example'), 501)

            # The exported private certificate is eligible and renews with a new key from the same authority.
            before = acm.describe_certificate(CertificateArn=arn)['Certificate']
            assert before['RenewalEligibility'] == 'ELIGIBLE', before
            acm.renew_certificate(CertificateArn=arn)
            renewed = acm.describe_certificate(CertificateArn=arn)['Certificate']
            assert renewed['Serial'] != before['Serial'] and renewed['Status'] == 'ISSUED' and renewed['CertificateArn'] == arn, renewed
            got = acm.get_certificate(CertificateArn=arn)
            new_leaf = x509.load_pem_x509_certificate(got['Certificate'].encode())
            new_leaf.verify_directly_issued_by(root_cert)
            new_key = serialization.load_pem_private_key(acm.export_certificate(CertificateArn=arn, Passphrase=b'correct horse')['PrivateKey'].encode(), b'correct horse')
            assert new_key.public_key().public_numbers() == new_leaf.public_key().public_numbers() != key.public_key().public_numbers()
            refused('ValidationException', lambda: acm.renew_certificate(CertificateArn=imported_arn), 400)
            refused('RequestInProgressException', lambda: acm.renew_certificate(CertificateArn=public), 400)

            # Revocation needs an export and a documented reason, and is permanent.
            doomed = acm.request_certificate(DomainName='old.lab.example', CertificateAuthorityArn=root, KeyAlgorithm='EC_prime256v1')['CertificateArn']
            refused('ConflictException', lambda: acm.revoke_certificate(CertificateArn=doomed, RevocationReason='SUPERSEDED'), 400)
            acm.export_certificate(CertificateArn=doomed, Passphrase=b'passphrase')
            refused('ValidationException', lambda: acm.revoke_certificate(CertificateArn=doomed, RevocationReason='KEY_COMPROMISE'), 400)
            assert acm.revoke_certificate(CertificateArn=doomed, RevocationReason='SUPERSEDED')['CertificateArn'] == doomed
            revoked = acm.describe_certificate(CertificateArn=doomed)['Certificate']
            assert revoked['Status'] == 'REVOKED' and revoked['RevocationReason'] == 'SUPERSEDED' and 'RevokedAt' in revoked, revoked
            refused('ConflictException', lambda: acm.revoke_certificate(CertificateArn=doomed, RevocationReason='UNSPECIFIED'), 400)
            refused('ValidationException', lambda: acm.renew_certificate(CertificateArn=doomed), 400)
            refused('ValidationException', lambda: acm.export_certificate(CertificateArn=doomed, Passphrase=b'passphrase'), 400)

            # An identity policy that denies ExportCertificate is evaluated before the certificate is read.
            team.control('PUT', '/_simulator/v1/iam/principals/acm-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['acm:GetCertificate', 'acm:DescribeCertificate'], 'Resource': arn},
                {'Effect': 'Deny', 'Action': 'acm:RenewCertificate', 'Resource': arn}]})
            reader = team.client('acm', team.control('POST', '/_simulator/v1/access', {'Principal': 'acm-reader'})['AccessToken'])
            assert reader.get_certificate(CertificateArn=arn)['Certificate'] == got['Certificate']
            refused('AccessDeniedException', lambda: reader.export_certificate(CertificateArn=arn, Passphrase=b'passphrase'), 403)
            refused('AccessDeniedException', lambda: reader.get_certificate(CertificateArn=imported_arn), 403)
            refused('AccessDeniedException', lambda: reader.renew_certificate(CertificateArn=arn), 403)
            refused('AccessDeniedException', lambda: reader.revoke_certificate(CertificateArn=arn, RevocationReason='UNSPECIFIED'), 403)

            # Certificates and keys survive a restart.
            team.stop()
            team.start()
            acm = team.client('acm')
            assert acm.get_certificate(CertificateArn=arn)['Certificate'] == got['Certificate']
            again = acm.export_certificate(CertificateArn=arn, Passphrase=b'correct horse')
            serialization.load_pem_private_key(again['PrivateKey'].encode(), b'correct horse')
            assert acm.describe_certificate(CertificateArn=arn)['Certificate']['Serial'] == renewed['Serial']
            assert acm.describe_certificate(CertificateArn=doomed)['Certificate']['Status'] == 'REVOKED'

            # Deleting a certificate deletes it and its key.
            for target in (arn, imported_arn, public, doomed):
                acm.delete_certificate(CertificateArn=target)
            assert acm.list_certificates()['CertificateSummaryList'] == []
            refused('ResourceNotFoundException', lambda: acm.get_certificate(CertificateArn=arn), 400)
        finally:
            if team.process is not None:
                team.stop()
    print('ACM private issuance from a local authority, encrypted export checked with OpenSSL, renewal, revocation, import, refusals, '
          'identity policies, restart persistence and cleanup passed.')


if __name__ == '__main__':
    main()
