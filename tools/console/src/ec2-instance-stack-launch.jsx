import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Form from '@cloudscape-design/components/form';
import FormField from '@cloudscape-design/components/form-field';
import Input from '@cloudscape-design/components/input';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Grid from '@cloudscape-design/components/grid';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {useLocale} from './i18n.jsx';
import {confirmInstanceStack, instanceStackInputProblem, instanceType, subnetCidr, submitInstanceStack, vpcCidr} from './ec2-instance-stack-launch.mjs';

export default function EC2InstanceStackLaunch({request, region, defaultImage = '', onDismiss, onSaving, onConfirmed}) {
  const {t} = useLocale();
  const [form, setForm] = useState({stackName: '', imageId: defaultImage, acknowledge: false});
  const [progress, setProgress] = useState('idle');
  const [receipt, setReceipt] = useState(null);
  const [instance, setInstance] = useState(null);
  const operation = useRef(null);
  const dispatched = useRef(false);
  useEffect(() => () => {
    operation.current?.abort();
    operation.current = null;
    onSaving(false);
  }, [request, region, onSaving]);
  const busy = progress === 'submitting' || progress === 'reading';
  const problem = instanceStackInputProblem(form);

  async function run(event, readOnly = false) {
    event.preventDefault();
    if (operation.current || (readOnly ? !receipt : dispatched.current || problem)) return;
    const controller = new AbortController();
    operation.current = controller;
    const current = () => operation.current === controller && !controller.signal.aborted;
    const options = {allowed: true, signal: controller.signal, onDispatch: () => {dispatched.current = true;}};
    let accepted = receipt;
    setProgress(readOnly ? 'reading' : 'submitting');
    onSaving(true);
    try {
      if (!readOnly) {
        accepted = await submitInstanceStack(request, region, form, options);
        if (!current()) return;
        setReceipt(accepted);
      }
      setProgress('reading');
      const confirmed = await confirmInstanceStack(request, region, accepted, options);
      if (current()) {
        setInstance(confirmed.instance);
        setProgress('confirmed');
        onConfirmed(confirmed.instance.id);
      }
    } catch {
      if (current()) setProgress(accepted ? 'unconfirmed' : dispatched.current ? 'unknown' : 'unavailable');
    } finally {
      if (current()) {
        operation.current = null;
        onSaving(false);
      }
    }
  }

  const close = () => { if (!operation.current) onDismiss(); };
  const title = t('Launch an instance', 'インスタンスを起動');
  const type = t('Instance type', 'インスタンスタイプ');
  const image = t('Amazon Machine Image (AMI)', 'Amazon マシンイメージ (AMI)');
  return <ContentLayout header={<Header variant="h1">{title}</Header>}>
    <form aria-label={title} onSubmit={run}>
      <Grid gridDefinition={[{colspan:{default:12,s:8}}, {colspan:{default:12,s:4}}]}>
        <SpaceBetween size="l">
          <Container header={<Header variant="h2">{t('Name and tags','名前とタグ')}</Header>}>
            <FormField label={t('Name', '名前')} constraintText={t(
              'Also used as the CloudFormation stack name. Begin with a letter; up to 128 letters, digits or hyphens.', 'CloudFormation のスタック名にも使用します。先頭を英字にし、英数字とハイフンで最大 128 文字。')}>
              <Input value={form.stackName} disabled={busy || dispatched.current}
                onChange={({detail}) => setForm({...form, stackName: detail.value})}/>
            </FormField>
          </Container>
          <Container header={<Header variant="h2">{t('Application and OS Images','アプリケーションおよび OS イメージ')}</Header>}>
            <FormField label={image}
              constraintText={t('Use an image ID from the local runtime configuration. No image is downloaded.', 'ローカル実行環境に設定済みのイメージ ID を入力してください。イメージはダウンロードしません。')}>
              <Input value={form.imageId} disabled={busy || dispatched.current}
                onChange={({detail}) => setForm({...form, imageId: detail.value})}/>
            </FormField>
          </Container>
          <Container header={<Header variant="h2">{type}</Header>}>{instanceType}</Container>
          <Container header={<Header variant="h2">{t('Network settings','ネットワーク設定')}</Header>}>
            <KeyValuePairs columns={2} items={[
              {label:'VPC', value:t('New VPC','新規 VPC')+' ('+vpcCidr+')'},
              {label:t('Subnet','サブネット'), value:t('Private','プライベート')+' ('+subnetCidr+')'},
              {label:t('Auto-assign public IP','パブリック IP の自動割り当て'), value:t('Disabled','無効')},
              {label:t('Security group','セキュリティグループ'), value:t('New group without inbound rules','受信ルールなしの新規グループ')},
            ]}/>
          </Container>
          <Checkbox checked={form.acknowledge} disabled={busy || dispatched.current}
            onChange={({detail}) => setForm({...form, acknowledge: detail.checked})}>
            {t('Acknowledge creation of a scoped IAM role and instance profile (CAPABILITY_IAM).', 'このインスタンス用の IAM ロールとインスタンスプロファイルの作成を承認します（CAPABILITY_IAM）。')}
          </Checkbox>
        </SpaceBetween>
        <Container header={<Header variant="h2">{t('Summary','概要')}</Header>}>
          <SpaceBetween size="m">
            <KeyValuePairs columns={1} items={[
              {label:t('Number of instances','インスタンス数'), value:'1'},
              {label:image, value:<span className="resource-identifier">{form.imageId || '—'}</span>},
              {label:type, value:instanceType},
              {label:t('Region','リージョン'), value:region},
            ]}/>
            {t('Delete the CloudFormation stack to remove the instance and its network.', 'インスタンスとネットワークを削除するには CloudFormation スタックを削除します。')}
            {progress === 'submitting' && <Alert type="info">{t(
              'Waiting for CloudFormation. Local startup can take about a minute; do not send another create request.',
              'CloudFormation の応答を待っています。ローカルでの起動に 1 分ほどかかることがあります。作成を再送しないでください。')}</Alert>}
            {receipt && <Alert type="info" header={t('CloudFormation request accepted', 'CloudFormation がリクエストを受け付けました')}>
              <span className="resource-identifier">{receipt.stackId}</span>
            </Alert>}
            {progress === 'confirmed' && <Alert type="success" header={t('Stack complete and instance record confirmed', 'スタック完了とインスタンスの登録を確認しました')}>
              <span className="resource-identifier">{instance.id}</span>{' '}{t(
                'Current guest liveness was not checked by this view.', 'この画面ではゲストが現在稼働しているかは確認していません。')}
            </Alert>}
            {progress === 'unavailable' && <Alert type="error">{t(
              'The session or local instance runtime is unavailable. No create request was sent.',
              'セッションまたはローカルのインスタンス実行環境が利用できません。作成リクエストは送信していません。')}</Alert>}
            {progress === 'unknown' && <Alert type="error">{t(
              'CloudFormation did not confirm the create request. Check the stack by name before another attempt; nothing was retried.',
              '作成リクエストを確認できませんでした。再度作成する前に CloudFormation でスタック名を確認してください。自動で再送していません。')}</Alert>}
            {progress === 'unconfirmed' && <Alert type="error">{t(
              'Could not confirm both stack completion and the corresponding EC2 record. Check status without sending another create request.',
              'スタックの完了と対応する EC2 の登録を確認できませんでした。作成を再送せず、状態を確認してください。')}</Alert>}
            <Form actions={<SpaceBetween direction="horizontal" size="xs">
              <Button disabled={busy} formAction="none" onClick={close}>{dispatched.current ? t('Close', '閉じる') : t('Cancel', 'キャンセル')}</Button>
              {receipt ? progress !== 'confirmed' &&
                <Button variant="primary" formAction="none" loading={busy} onClick={event => run(event, true)}>
                  {t('Check stack and instance status', 'スタックとインスタンスの状態を確認')}
                </Button> : <Button variant="primary" formAction="submit" loading={busy} disabled={!!problem || dispatched.current}>
                {t('Launch instance', 'インスタンスを起動')}
              </Button>}
            </SpaceBetween>}/>
          </SpaceBetween>
        </Container>
      </Grid>
    </form>
  </ContentLayout>;
}
