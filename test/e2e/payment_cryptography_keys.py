"""AWS Payment Cryptography through the real binary and boto3: keys, aliases,
cryptographic requests, a participant policy, a restart and cleanup.

The service-scripts job of a manual CI run starts it. By hand:
    SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/payment_cryptography_keys.py
No AWS account, credentials or network.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team
from scalar_reference import Reference

SYMMETRIC = {'Encrypt': True, 'Decrypt': True, 'Wrap': True, 'Unwrap': True}
BLOCK_1, BLOCK_2 = '00112233445566778899AABBCCDDEEFF', '0F1E2D3C4B5A69788796A5B4C3D2E1F0'


def refused(code, status, function, **arguments):
    try:
        function(**arguments)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'{function.__name__} was not refused with {code}')


def create(control, usage, algorithm, modes):
    return control.create_key(Exportable=False, KeyAttributes={
        'KeyUsage': usage, 'KeyClass': 'SYMMETRIC_KEY', 'KeyAlgorithm': algorithm, 'KeyModesOfUse': modes})['Key']


def xor(a, b):
    return bytes(x ^ y for x, y in zip(bytes.fromhex(a), bytes.fromhex(b))).hex().upper()


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-paymentcrypto-') as directory:
        team = Team(directory)
        team.start()
        try:
            control, data = team.client('payment-cryptography'), team.client('payment-cryptography-data')
            dek = create(control, 'TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY', 'AES_256', SYMMETRIC)
            mac_key = create(control, 'TR31_M6_ISO_9797_5_CMAC_KEY', 'AES_128', {'Generate': True, 'Verify': True})
            cvk = create(control, 'TR31_C0_CARD_VERIFICATION_KEY', 'TDES_2KEY', {'Generate': True, 'Verify': True})
            assert dek['KeyState'] == 'CREATE_COMPLETE' and dek['Enabled'] and dek['KeyCheckValueAlgorithm'] == 'CMAC'
            assert cvk['KeyCheckValueAlgorithm'] == 'ANSI_X9_24' and len(cvk['KeyCheckValue']) == 6
            control.create_alias(AliasName='alias/e2e-dek', KeyArn=dek['KeyArn'])
            assert control.get_key(KeyIdentifier='alias/e2e-dek')['Key']['KeyArn'] == dek['KeyArn']

            # CBC with a zero vector chains ECB: C1 = E(P1), C2 = E(P2 xor C1).
            ecb = lambda text: data.encrypt_data(KeyIdentifier='alias/e2e-dek', PlainText=text,
                                                 EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})['CipherText']
            cbc = data.encrypt_data(KeyIdentifier=dek['KeyArn'], PlainText=BLOCK_1 + BLOCK_2,
                                    EncryptionAttributes={'Symmetric': {'Mode': 'CBC'}})
            assert cbc['KeyArn'] == dek['KeyArn'] and cbc['KeyCheckValue'] == dek['KeyCheckValue']
            first = ecb(BLOCK_1)
            assert cbc['CipherText'] == first + ecb(xor(BLOCK_2, first)), cbc['CipherText']
            assert first != BLOCK_1 and ecb(BLOCK_1) == first
            plain = data.decrypt_data(KeyIdentifier='alias/e2e-dek', CipherText=cbc['CipherText'],
                                      DecryptionAttributes={'Symmetric': {'Mode': 'CBC'}})['PlainText']
            assert plain == BLOCK_1 + BLOCK_2
            refused('ValidationException', 400, data.encrypt_data, KeyIdentifier=dek['KeyArn'], PlainText='0011',
                    EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})
            refused('ValidationException', 400, data.encrypt_data, KeyIdentifier=mac_key['KeyArn'], PlainText=BLOCK_1,
                    EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})

            mac = data.generate_mac(KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_1, GenerationAttributes={'Algorithm': 'CMAC'})['Mac']
            short = data.generate_mac(KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_1, GenerationAttributes={'Algorithm': 'CMAC'}, MacLength=8)['Mac']
            assert len(mac) == 32 and short == mac[:8]
            data.verify_mac(KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_1, Mac=mac, VerificationAttributes={'Algorithm': 'CMAC'})
            failed = refused('VerificationFailedException', 400, data.verify_mac, KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_2,
                             Mac=mac, VerificationAttributes={'Algorithm': 'CMAC'})
            assert failed['Reason'] == 'INVALID_MAC', failed

            card = {'KeyIdentifier': cvk['KeyArn'], 'PrimaryAccountNumber': '171234567890123'}
            cvv2 = data.generate_card_validation_data(**card, GenerationAttributes={'CardVerificationValue2': {'CardExpiryDate': '0127'}})['ValidationData']
            zero = data.generate_card_validation_data(**card, GenerationAttributes={'CardVerificationValue1': {'CardExpiryDate': '0127', 'ServiceCode': '000'}})['ValidationData']
            assert len(cvv2) == 3 and cvv2.isdigit() and cvv2 == zero
            data.verify_card_validation_data(**card, VerificationAttributes={'CardVerificationValue2': {'CardExpiryDate': '0127'}}, ValidationData=cvv2)
            wrong = f'{(int(cvv2) + 1) % 1000:03d}'
            failed = refused('VerificationFailedException', 400, data.verify_card_validation_data, **card,
                             VerificationAttributes={'CardVerificationValue2': {'CardExpiryDate': '0127'}}, ValidationData=wrong)
            assert failed['Reason'] == 'INVALID_VALIDATION_DATA', failed

            # The API reference reads the same key and encrypts to the same text.
            with Reference(team) as reference:
                seen = reference.target('payment-cryptography', 'GetKey', {'KeyIdentifier': 'alias/e2e-dek'})['Key']
                assert (seen['KeyArn'], seen['KeyCheckValue'], seen['KeyState']) == (dek['KeyArn'], dek['KeyCheckValue'], 'CREATE_COMPLETE'), seen
                sent = reference.rest('payment-cryptography-data', 'EncryptData', 'POST', '/keys/{KeyIdentifier}/encrypt', {'KeyIdentifier': dek['KeyArn']},
                                      {'PlainText': BLOCK_1, 'EncryptionAttributes': {'Symmetric': {'Mode': 'ECB'}}})
                assert sent['CipherText'] == first, sent

            # A participant allowed to encrypt through the alias and its key only.
            team.control('PUT', '/_simulator/v1/iam/principals/pc-clerk/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'payment-cryptography:EncryptData',
                 'Resource': [dek['KeyArn'], 'arn:aws:payment-cryptography:us-east-1:000000000000:alias/e2e-dek']}]})
            clerk = team.control('POST', '/_simulator/v1/access', {'Principal': 'pc-clerk'})['AccessToken']
            clerk_data, clerk_control = team.client('payment-cryptography-data', clerk), team.client('payment-cryptography', clerk)
            assert clerk_data.encrypt_data(KeyIdentifier='alias/e2e-dek', PlainText=BLOCK_1,
                                           EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})['CipherText'] == first
            refused('AccessDeniedException', 403, clerk_data.decrypt_data, KeyIdentifier='alias/e2e-dek', CipherText=first,
                    DecryptionAttributes={'Symmetric': {'Mode': 'ECB'}})
            refused('AccessDeniedException', 403, clerk_data.generate_mac, KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_1,
                    GenerationAttributes={'Algorithm': 'CMAC'})
            refused('AccessDeniedException', 403, clerk_data.encrypt_data, KeyIdentifier='alias/e2e-absent', PlainText=BLOCK_1,
                    EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})
            refused('AccessDeniedException', 400, clerk_control.get_key, KeyIdentifier=dek['KeyArn'])
            refused('AccessDeniedException', 400, clerk_control.delete_key, KeyIdentifier=dek['KeyArn'])
            refused('AccessDeniedException', 400, clerk_control.list_keys)
            assert control.get_key(KeyIdentifier=dek['KeyArn'])['Key']['KeyState'] == 'CREATE_COMPLETE'

            # CreateKey with Tags also needs TagResource; without tags it does not.
            team.control('PUT', '/_simulator/v1/iam/principals/pc-maker/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['payment-cryptography:CreateKey', 'payment-cryptography:DeleteKey'], 'Resource': '*'}]})
            maker = team.client('payment-cryptography', team.control('POST', '/_simulator/v1/access', {'Principal': 'pc-maker'})['AccessToken'])
            attributes = {'KeyUsage': 'TR31_M7_HMAC_KEY', 'KeyClass': 'SYMMETRIC_KEY', 'KeyAlgorithm': 'HMAC_SHA256', 'KeyModesOfUse': {'Generate': True}}
            keys_before = len(control.list_keys()['Keys'])
            refused('AccessDeniedException', 400, maker.create_key, Exportable=False, KeyAttributes=attributes, Tags=[{'Key': 'team', 'Value': 'a'}])
            assert len(control.list_keys()['Keys']) == keys_before
            made = maker.create_key(Exportable=False, KeyAttributes=attributes)['Key']
            refused('AccessDeniedException', 400, maker.tag_resource, ResourceArn=made['KeyArn'], Tags=[{'Key': 'team', 'Value': 'a'}])
            assert control.list_tags_for_resource(ResourceArn=made['KeyArn'])['Tags'] == []
            maker.delete_key(KeyIdentifier=made['KeyArn'], DeleteKeyInDays=3)

            control.stop_key_usage(KeyIdentifier=mac_key['KeyArn'])
            refused('ValidationException', 400, data.generate_mac, KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_1,
                    GenerationAttributes={'Algorithm': 'CMAC'})
            pending = control.delete_key(KeyIdentifier=cvk['KeyArn'], DeleteKeyInDays=3)['Key']
            assert pending['KeyState'] == 'DELETE_PENDING' and not pending['Enabled']
            assert (pending['DeletePendingTimestamp'] - pending['CreateTimestamp']).days in (2, 3)

            team.stop()
            team.start()
            control, data = team.client('payment-cryptography'), team.client('payment-cryptography-data')
            assert {k['KeyArn']: (k['KeyState'], k['Enabled']) for k in control.list_keys()['Keys']} == {
                dek['KeyArn']: ('CREATE_COMPLETE', True), mac_key['KeyArn']: ('CREATE_COMPLETE', False), cvk['KeyArn']: ('DELETE_PENDING', False),
                made['KeyArn']: ('DELETE_PENDING', False)}
            assert data.decrypt_data(KeyIdentifier='alias/e2e-dek', CipherText=cbc['CipherText'],
                                     DecryptionAttributes={'Symmetric': {'Mode': 'CBC'}})['PlainText'] == BLOCK_1 + BLOCK_2
            control.start_key_usage(KeyIdentifier=mac_key['KeyArn'])
            data.verify_mac(KeyIdentifier=mac_key['KeyArn'], MessageData=BLOCK_1, Mac=mac, VerificationAttributes={'Algorithm': 'CMAC'})
            restored = control.restore_key(KeyIdentifier=cvk['KeyArn'])['Key']
            assert restored['KeyState'] == 'CREATE_COMPLETE' and 'DeletePendingTimestamp' not in restored
            control.start_key_usage(KeyIdentifier=cvk['KeyArn'])
            data.verify_card_validation_data(**card, VerificationAttributes={'CardVerificationValue2': {'CardExpiryDate': '0127'}}, ValidationData=cvv2)

            control.delete_alias(AliasName='alias/e2e-dek')
            refused('ResourceNotFoundException', 404, data.encrypt_data, KeyIdentifier='alias/e2e-dek', PlainText=BLOCK_1,
                    EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})
            for key in (dek, mac_key, cvk):
                control.delete_key(KeyIdentifier=key['KeyArn'], DeleteKeyInDays=3)
            assert not control.list_aliases()['Aliases'] and not control.list_keys(KeyState='CREATE_COMPLETE')['Keys']
            refused('ValidationException', 400, data.encrypt_data, KeyIdentifier=dek['KeyArn'], PlainText=BLOCK_1,
                    EncryptionAttributes={'Symmetric': {'Mode': 'ECB'}})
        finally:
            if team.process is not None:
                team.stop()
    print('Payment Cryptography keys, alias, CBC/ECB relation, CMAC, CVV2, participant policy, restart and cleanup passed.')


if __name__ == '__main__':
    main()
