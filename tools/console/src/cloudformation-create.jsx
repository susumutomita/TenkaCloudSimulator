import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import FormField from '@cloudscape-design/components/form-field';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {templatePreviewByteLimit, templatePreviewInputProblem, validateEC2Template} from './ec2-template-preview.mjs';
import {parseStackReceipt} from './ec2-instance-stack-launch.mjs';

const example = `Resources:
  Network:
    Type: AWS::EC2::VPC
    Properties:
      CidrBlock: 10.91.0.0/16
  Subnet:
    Type: AWS::EC2::Subnet
    Properties:
      VpcId: !Ref Network
      CidrBlock: 10.91.1.0/24
Outputs:
  VpcId:
    Value: !Ref Network`;

export default function CreateStack({request, region, cfn, acquireWrite, onDismiss, onCreated}) {
  const {t} = useLocale();
  const [name, setName] = useState('');
  const [body, setBody] = useState('');
  const [declaration, setDeclaration] = useState(null);
  const [values, setValues] = useState({});
  const [approved, setApproved] = useState(false);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {
    active.current?.abort();
    active.current = null;
  }, []);

  function edit(text) {
    setBody(text);
    setDeclaration(null);
    setValues({});
    setApproved(false);
    setError('');
  }
  async function run(operation) {
    if (active.current) return;
    const release = acquireWrite();
    if (!release) return;
    const controller = new AbortController();
    active.current = controller;
    setBusy(true);
    setError('');
    try {
      await operation(controller.signal);
    } catch (cause) {
      if (!controller.signal.aborted) setError(cause.message);
    } finally {
      active.current = null;
      setBusy(false);
      release();
    }
  }
  async function readFile(file) {
    // Keep the last draft intact unless the replacement decodes successfully.
    if (file.size > templatePreviewByteLimit) throw Error(t('Maximum file size is 51,200 bytes.', 'ファイルは 51,200 バイトまでです。'));
    edit(new TextDecoder('utf-8', {fatal: true}).decode(await file.arrayBuffer()));
  }
  async function validate(signal) {
    const result = await validateEC2Template(request, region, body, {signal});
    if (!signal.aborted) setDeclaration(result);
  }
  async function create(signal) {
    const input = {StackName: name, TemplateBody: body};
    if (declaration.acknowledgement) {
      if (!approved) return;
      input['Capabilities.member.1'] = declaration.acknowledgement;
    }
    let index = 0;
    for (const {name: key} of declaration.parameters) {
      if (!Object.hasOwn(values, key) || !values[key]) continue;
      const prefix = 'Parameters.member.' + (++index);
      input[prefix + '.ParameterKey'] = key;
      input[prefix + '.ParameterValue'] = values[key];
    }
    const response = await cfn('CreateStack', input);
    if (signal.aborted) return;
    try {
      parseStackReceipt(response, region, name);
    } catch {
      throw Error(t('Could not confirm creation. Check the stacks list before retrying.', '作成を確認できませんでした。再試行の前に一覧を確認してください。'));
    }
    onCreated(name);
  }
  const problem = templatePreviewInputProblem(body);
  const validName = /^[A-Za-z][A-Za-z0-9-]{0,127}$/.test(name);
  const title = t('Create stack', 'スタックを作成');
  return <Modal visible size="large" header={title} onDismiss={() => !busy && onDismiss()}
    closeAriaLabel={t('Close dialog','ダイアログを閉じる')}
    footer={<SpaceBetween direction="horizontal" size="xs">
      <Button disabled={busy} onClick={onDismiss}>{t('Cancel','キャンセル')}</Button>
      {declaration
        ? <Button variant="primary" disabled={!validName || (!!declaration.acknowledgement && !approved)}
            loading={busy} onClick={() => run(create)}>{title}</Button>
        : <Button variant="primary" disabled={!!problem} loading={busy}
            onClick={() => run(validate)}>{t('Validate template','テンプレートを検証')}</Button>}
    </SpaceBetween>}>
    <SpaceBetween size="m">
      <FormField label={t('Stack name','スタック名')} constraintText={region}
        errorText={name && !validName ? t('Start with a letter. Use up to 128 letters, digits or hyphens.', '英字で始まる半角英数字とハイフンを128文字以内で入力してください。') : undefined}>
        <Input autoFocus disabled={busy} value={name} onChange={({detail}) => setName(detail.value)}/>
      </FormField>
      <SpaceBetween direction="horizontal" size="s">
        <input type="file" aria-label={t('Template file','テンプレートファイル')} accept=".json,.yaml,.yml" disabled={busy}
          onChange={({target}) => {
            const file = target.files[0];
            target.value = '';
            if (file) run(() => readFile(file));
          }}/>
        <Button disabled={busy || !!body} onClick={() => edit(example)}>{t('Use VPC example','VPC の例を使用')}</Button>
      </SpaceBetween>
      <FormField label={t('Template body (JSON or YAML)','テンプレート本文 (JSON または YAML)')}
        errorText={problem === 'size' ? t('Limit 51,200 bytes.', '上限は 51,200 バイトです。') : undefined}>
        <Textarea rows={10} disabled={busy} value={body} onChange={({detail}) => edit(detail.value)}/>
      </FormField>
      {declaration && <Alert type="success">{t('Template validated. Leave parameters blank to use template defaults.', 'テンプレートを検証しました。空欄のパラメーターにはテンプレートの既定値を使用します。')}</Alert>}
      {declaration?.parameters.map(({name: key, noEcho}) => {
        const props = {
          disabled: busy,
          value: Object.hasOwn(values, key) ? values[key] : '',
          onChange: ({detail}) => setValues({...values, [key]: detail.value}),
        };
        // Password inputs silently remove line breaks on paste.
        function checkMaskedInput(event) {
          const transfer = event.clipboardData || event.dataTransfer;
          if (noEcho && /[\r\n]/.test(transfer.getData('text/plain'))) {
            event.preventDefault();
            setError(t('Masked parameters require a single line.', 'マスクされたパラメーターは1行で入力してください。'));
          }
        }
        return <div key={key} onPaste={checkMaskedInput} onDrop={checkMaskedInput}>
          <FormField label={key}>
            {noEcho ? <Input type="password" {...props}/> : <Textarea rows={2} {...props}/>}
          </FormField>
        </div>;
      })}
      {declaration?.acknowledgement && <Checkbox checked={approved} disabled={busy}
        onChange={({detail}) => setApproved(detail.checked)}>
        {t('Allow creation of IAM resources','IAM リソースの作成を許可')} ({declaration.acknowledgement})
      </Checkbox>}
      {error && <Alert type="error">{error}</Alert>}
    </SpaceBetween>
  </Modal>;
}
