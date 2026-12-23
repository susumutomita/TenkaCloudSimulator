import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import FormField from '@cloudscape-design/components/form-field';
import Input from '@cloudscape-design/components/input';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Wizard from '@cloudscape-design/components/wizard';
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
  const [step, setStep] = useState(0);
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
    if (!signal.aborted) {
      setDeclaration(result);
      setStep(1);
    }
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
  const needsApproval = declaration?.acknowledgement && !approved;
  function navigate(target) {
    if (busy) return;
    setError('');
    if (target > step) {
      if (step === 0) {
        if (problem) return setError(t('Provide a template of up to 51,200 bytes.', '51,200 バイト以内のテンプレートを指定してください。'));
        return run(validate);
      }
      if (step === 1 && !validName) return setError(t('Enter a valid stack name.', '有効なスタック名を入力してください。'));
      // Cloudscape keeps previously visited steps clickable after template changes.
      if (target === 3 && needsApproval) {
        setStep(2);
        setError(t('Acknowledge IAM resource creation to continue.', 'IAM リソースの作成を承認してください。'));
        return;
      }
    }
    setStep(target);
  }
  const template = <Container header={<Header variant="h2">{t('Specify template','テンプレートの指定')}</Header>}>
    <SpaceBetween size="m">
      <Header variant="h3" description={t('Next validates the uploaded or pasted template.', '「次へ」で選択または貼り付けたテンプレートを検証します。')}>
        {t('Upload a template file','テンプレートファイルのアップロード')}
      </Header>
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
    </SpaceBetween>
  </Container>;
  const details = <Container header={<Header variant="h2">{t('Stack name','スタック名')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Stack name','スタック名')} constraintText={region}
        errorText={name && !validName ? t('Start with a letter. Use up to 128 letters, digits or hyphens.', '英字で始まる半角英数字とハイフンを128文字以内で入力してください。') : undefined}>
        <Input disabled={busy} value={name} onChange={({detail}) => setName(detail.value)}/>
      </FormField>
      <Header variant="h2">{t('Parameters','パラメーター')}</Header>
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
    </SpaceBetween>
  </Container>;
  const capabilities = t('Capabilities','機能');
  const options = <Container header={<Header variant="h2">{capabilities}</Header>}>
    {declaration?.acknowledgement ? <Checkbox checked={approved} disabled={busy}
      onChange={({detail}) => setApproved(detail.checked)}>
      {t('I acknowledge that this template may create IAM resources.', 'このテンプレートによって IAM リソースが作成される場合があることを承認します。')} ({declaration.acknowledgement})
    </Checkbox> : t('No IAM capabilities required.', 'IAM の承認は不要です。')}
  </Container>;
  const review = <Container header={<Header variant="h2" actions={<Button onClick={() => navigate(1)} disabled={busy}>{t('Edit','編集')}</Button>}>
    {t('Stack details','スタックの詳細')}
  </Header>}>
    <KeyValuePairs columns={1} items={[
      {label: t('Stack name','スタック名'), value: name},
      {label: t('Region','リージョン'), value: region},
      {label: capabilities, value: declaration?.acknowledgement || '—'},
      ...(declaration?.parameters || []).map(({name: key, noEcho}) => ({
        label: key,
        value: noEcho ? '****' : <span style={{whiteSpace:'pre-wrap',overflowWrap:'anywhere'}}>
          {Object.hasOwn(values, key) && values[key] ? values[key] : t('Template default','テンプレートの既定値')}
        </span>,
      })),
    ]}/>
  </Container>;
  return <Wizard activeStepIndex={step} isLoadingNextStep={busy}
    onCancel={() => !busy && onDismiss()}
    onNavigate={({detail}) => navigate(detail.requestedStepIndex)}
    onSubmit={() => {
      if (step === 3 && validName && declaration && !needsApproval) run(create);
    }}
    i18nStrings={{
      stepNumberLabel: n => t('Step ','ステップ ') + n,
      collapsedStepsLabel: (n, total) => t('Step ','ステップ ') + n + ' / ' + total,
      navigationAriaLabel: t('Create stack','スタックを作成'),
      cancelButton: t('Cancel','キャンセル'), previousButton: t('Previous','前へ'),
      nextButton: t('Next','次へ'), submitButton: t('Submit','送信'),
    }}
    steps={[
      {title: t('Create stack','スタックを作成'), content: template},
      {title: t('Specify stack details','スタックの詳細を指定'), content: details},
      {title: t('Configure stack options','スタックオプションの設定'), content: options},
      {title: t('Review and create','確認して作成'), content: review},
    ].map(item => ({...item, errorText: error}))}/>;
}
