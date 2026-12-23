import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {latticeView} from './vpc-lattice.mjs';

// Associations and the auth policy of one service network or service, from
// the simulator's own VPC Lattice API. The parent mounts one panel per
// resource (keyed by Region and ARN), so a view never outlives its resource.
export default function LatticeAccess({request, region, target, t}) {
  const [state, setState] = useState(null);
  const [inputs, setInputs] = useState({service: '', vpc: '', policy: null});
  const view = useRef(null);
  useEffect(() => {
    const next = latticeView({request, region, target, notify: setState});
    view.current = next;
    next.load();
    return () => next.close();
  }, [request, region, target.kind, target.id, target.arn]);
  if (!state) return null;
  const network = target.kind === 'serviceNetwork';
  const busy = state.write.busy;
  const done = {associated: t('Association created.', '関連付けを作成しました。'), disassociated: t('Association deleted.', '関連付けを削除しました。'),
    saved: t('Auth policy saved.', '認証ポリシーを保存しました。'), deleted: t('Auth policy deleted.', '認証ポリシーを削除しました。')}[state.write.done];
  const policyText = inputs.policy ?? state.policy.value?.policy ?? '';
  const table = (kind, title, otherHeader, emptyText) => {
    const list = state[kind];
    return <SpaceBetween size="xs">
      {list.error && <Alert type="error" header={title}>{list.error}</Alert>}
      <Table items={list.rows} trackBy="id" wrapLines loading={list.loading} loadingText={t('Loading associations', '関連付けを読み込み中')}
        ariaLabels={{tableLabel: title}} empty={<Box textAlign="center" color="inherit">{emptyText}</Box>}
        header={<Header variant="h3" counter={'(' + list.rows.length + ')'}
          actions={<Button iconName="refresh" disabled={list.loading} ariaLabel={t('Refresh', '更新') + ': ' + title} onClick={() => view.current.reload(kind)}/>}>{title}</Header>}
        columnDefinitions={[
          {id: 'id', header: t('Association', '関連付け'), minWidth: 230, cell: a => <span className="catalog-key">{a.id}</span>, isRowHeader: true},
          {id: 'other', header: otherHeader, minWidth: 230, cell: a => <span className="catalog-key">{network || kind === 'vpc' ? a.other : a.network}</span>},
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: a => network ? a.name : a.networkName},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: a => a.status},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: a => a.created},
          {id: 'actions', header: t('Actions', '操作'), minWidth: 120, cell: a => <Button variant="inline-link" disabled={busy}
            ariaLabel={t('Delete association', '関連付けを削除') + ' ' + a.id} onClick={() => view.current.disassociate(kind, a.id)}>{t('Delete', '削除')}</Button>},
        ]}/>
      {network && <SpaceBetween direction="horizontal" size="xs" alignItems="end">
        <FormField label={kind === 'vpc' ? t('VPC ID to associate', '関連付ける VPC ID') : t('Service ID to associate', '関連付けるサービス ID')}>
          <Input value={inputs[kind]} disabled={busy} placeholder={kind === 'vpc' ? 'vpc-0123456789abcdef0' : 'svc-0123456789abcdefg'}
            onChange={({detail}) => setInputs(current => ({...current, [kind]: detail.value}))}/>
        </FormField>
        <Button disabled={busy || !inputs[kind].trim()} onClick={async () => {
          if (await view.current.associate(kind, inputs[kind].trim())) setInputs(current => ({...current, [kind]: ''}));
        }}>{kind === 'vpc' ? t('Associate VPC', 'VPC を関連付け') : t('Associate service', 'サービスを関連付け')}</Button>
      </SpaceBetween>}
    </SpaceBetween>;
  };
  return <SpaceBetween size="l">
    <Header variant="h2" description={t('Stored associations and auth policy. A local request resolves through them at /_vpc-lattice/{Region}/{VPC ID}/{service domain name}/{port}/{path}; a listener answers a fixed response or forwards the request to a Lambda function of the simulator.',
      '保存された関連付けと認証ポリシーです。ローカルリクエストは /_vpc-lattice/{リージョン}/{VPC ID}/{サービスのドメイン名}/{ポート}/{パス} でこれらを通して解決され、リスナーは固定レスポンスを返すか、シミュレーターの Lambda 関数に転送します。')}>
      {t('Associations and access', '関連付けとアクセス')}</Header>
    {state.write.error && <Alert type="error" header={t('The change was refused', '変更は拒否されました')}>{state.write.error}</Alert>}
    {done && <Alert type="success">{done}</Alert>}
    {table('service', t('Service associations', 'サービスの関連付け'), network ? t('Service', 'サービス') : t('Service network', 'サービスネットワーク'),
      t('No service association.', 'サービスの関連付けはありません。'))}
    {network && table('vpc', t('VPC associations', 'VPC の関連付け'), 'VPC', t('No VPC association.', 'VPC の関連付けはありません。'))}
    <SpaceBetween size="xs">
      <Header variant="h3" description={state.policy.loading ? '' : state.policy.value
        ? t('State', '状態') + ': ' + state.policy.value.state + (state.policy.value.updated ? ' / ' + state.policy.value.updated : '')
        : t('No auth policy is stored. With auth type AWS_IAM every request is denied.', '認証ポリシーは保存されていません。認証タイプが AWS_IAM の場合、すべてのリクエストが拒否されます。')}
        actions={<Button iconName="refresh" disabled={state.policy.loading} ariaLabel={t('Refresh auth policy', '認証ポリシーを更新')}
          onClick={() => {setInputs(current => ({...current, policy: null})); view.current.reload('policy');}}/>}>{t('Auth policy', '認証ポリシー')}</Header>
      {state.policy.error && <Alert type="error" header={t('Auth policy', '認証ポリシー')}>{state.policy.error}</Alert>}
      <FormField label={t('Auth policy JSON (one line)', '認証ポリシー JSON（1 行）')}
        constraintText={t('Effect, Principal, Action and Resource are evaluated. Condition, NotPrincipal, NotAction and NotResource are refused.',
          'Effect、Principal、Action、Resource を評価します。Condition、NotPrincipal、NotAction、NotResource は拒否されます。')}>
        <Textarea value={policyText} rows={4} disabled={busy || state.policy.loading || !!state.policy.error}
          onChange={({detail}) => setInputs(current => ({...current, policy: detail.value}))}/>
      </FormField>
      <SpaceBetween direction="horizontal" size="xs">
        <Button variant="primary" disabled={busy || state.policy.loading || !!state.policy.error || !policyText.trim()} onClick={async () => {
          if (await view.current.savePolicy(policyText)) setInputs(current => ({...current, policy: null}));
        }}>{t('Save auth policy', '認証ポリシーを保存')}</Button>
        <Button disabled={busy || state.policy.loading || !state.policy.value} onClick={async () => {
          if (await view.current.deletePolicy()) setInputs(current => ({...current, policy: null}));
        }}>{t('Delete auth policy', '認証ポリシーを削除')}</Button>
      </SpaceBetween>
    </SpaceBetween>
  </SpaceBetween>;
}
