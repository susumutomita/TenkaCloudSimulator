import React, {useEffect, useReducer, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {PRINCIPAL_TYPES, createAssignments, createdAt, validPrincipalId} from './identitycenter-assignments.mjs';

export default function IdentityCenterAssignments({region, request}) {
  const {t} = useLocale();
  const [, render] = useReducer(n => n + 1, 0);
  const store = useRef(null);
  const [type, setType] = useState(PRINCIPAL_TYPES[0]);
  const [principal, setPrincipal] = useState('');
  useEffect(() => {
    const created = createAssignments({request, region, notify: render});
    store.current = created;
    created.loadInstances();
    return () => created.close();
  }, []);
  if (!store.current) return null;
  const s = store.current.state;
  const option = (value, label) => value ? {value, label: label || value} : null;
  const short = arn => arn.slice(arn.lastIndexOf('/') + 1);
  const requests = (title, list) => <SpaceBetween size="xs">{list.error && <Alert type="error">{list.error}</Alert>}<Table variant="embedded" header={<Header variant="h3" counter={'(' + list.items.length + ')'}>{title}</Header>}
    loading={list.loading} loadingText={t('Loading', '読み込み中')} items={list.items} trackBy="RequestId"
    empty={<Box textAlign="center">{t('No requests', 'リクエストはありません')}</Box>}
    columnDefinitions={[
      {id: 'id', header: t('Request ID', 'リクエスト ID'), cell: item => item.RequestId, minWidth: 300},
      {id: 'status', header: t('Status', '状態'), cell: item => item.Status, minWidth: 140},
      {id: 'created', header: t('Created', '作成日時'), cell: item => createdAt(item.CreatedDate), minWidth: 220}]}/></SpaceBetween>;
  return <Container header={<Header variant="h2" description={t('An assignment is recorded state only: no user, group, IAM role, portal or token exists, so it gives nobody access. A request is IN_PROGRESS for two seconds, then SUCCEEDED.', '割り当ては記録だけです。ユーザー、グループ、IAM ロール、ポータル、トークンは存在しないため、誰にもアクセス権を与えません。リクエストは 2 秒間 IN_PROGRESS になり、その後 SUCCEEDED になります。')}
    actions={<Button iconName="refresh" disabled={!s.instance} onClick={() => store.current.refresh()}>{t('Refresh', '更新')}</Button>}>{t('Account assignments', 'アカウント割り当て')}</Header>}>
    <SpaceBetween size="m">
      {s.instances.error && <Alert type="error">{s.instances.error}</Alert>}
      <FormField label={t('Instance', 'インスタンス')}>
        <Select selectedOption={option(s.instance, s.instances.items.find(i => i.InstanceArn === s.instance)?.Name)} statusType={s.instances.loading ? 'loading' : 'finished'}
          placeholder={t('Create an instance first', '先にインスタンスを作成してください')} empty={t('No instance', 'インスタンスはありません')}
          options={s.instances.items.map(i => option(i.InstanceArn, i.Name))} onChange={({detail}) => store.current.selectInstance(detail.selectedOption.value)}/>
      </FormField>
      {s.sets.error && <Alert type="error">{s.sets.error}</Alert>}
      <FormField label={t('Permission set', '許可セット')} description={s.account && t('Target account ' + s.account, '対象アカウント ' + s.account)}>
        <Select selectedOption={option(s.set, s.set && short(s.set))} disabled={!s.instance} statusType={s.sets.loading ? 'loading' : 'finished'}
          placeholder={t('Choose a permission set', '許可セットを選択')} empty={t('No permission set', '許可セットはありません')}
          options={s.sets.items.map(arn => option(arn, short(arn)))} onChange={({detail}) => store.current.selectSet(detail.selectedOption.value)}/>
      </FormField>
      {s.assignments.error && <Alert type="error">{s.assignments.error}</Alert>}
      <Table variant="embedded" header={<Header variant="h3" counter={'(' + s.assignments.items.length + (s.assignments.more ? '+' : '') + ')'}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={s.assignments.loading || s.assignments.page === 0} onClick={() => store.current.previous()}>{t('Previous', '前へ')}</Button>
          <Button disabled={s.assignments.loading || !s.assignments.more} onClick={() => store.current.next()}>{t('Next', '次へ')}</Button>
        </SpaceBetween>}>{t('Assignments, page ', '割り当て ページ ') + (s.assignments.page + 1)}</Header>}
        loading={s.assignments.loading} loadingText={t('Loading', '読み込み中')} items={s.assignments.items} trackBy={item => item.PrincipalType + '/' + item.PrincipalId}
        empty={<Box textAlign="center">{s.set ? t('No assignments', '割り当てはありません') : t('Choose a permission set', '許可セットを選択')}</Box>}
        columnDefinitions={[
          {id: 'type', header: t('Principal type', 'プリンシパルの種類'), cell: item => item.PrincipalType, minWidth: 160},
          {id: 'id', header: t('Principal ID', 'プリンシパル ID'), cell: item => item.PrincipalId, minWidth: 320},
          {id: 'remove', header: t('Actions', '操作'), minWidth: 140, cell: item => <Button variant="inline-link" disabled={s.write.busy} onClick={() => store.current.remove(item)}>{t('Delete', '削除')}</Button>}]}/>
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Principal type', 'プリンシパルの種類')}>
          <Select selectedOption={option(type)} options={PRINCIPAL_TYPES.map(v => option(v))} onChange={({detail}) => setType(detail.selectedOption.value)}/>
        </FormField>
        <FormField label={t('Principal ID', 'プリンシパル ID')} constraintText={t('A GUID. No identity store exists, so it is not checked against any user or group.', 'GUID 形式です。ID ストアが存在しないため、ユーザーやグループとの照合は行いません。')}
          errorText={principal && !validPrincipalId(principal) ? t('Use a GUID such as f81d4fae-7dec-11d0-a765-00a0c91e6bf6.', 'f81d4fae-7dec-11d0-a765-00a0c91e6bf6 のような GUID を指定してください。') : undefined}>
          <Input value={principal} onChange={({detail}) => setPrincipal(detail.value.trim())}/>
        </FormField>
        <FormField label={t('Create', '作成')}>
          <Button variant="primary" loading={s.write.busy} disabled={!s.set || !validPrincipalId(principal)} onClick={() => store.current.create(type, principal)}>{t('Create assignment', '割り当てを作成')}</Button>
        </FormField>
      </SpaceBetween>
      {s.write.error && <Alert type="error">{s.write.error}</Alert>}
      {s.write.success && <Alert type="success">{t('Request accepted: ', 'リクエストを受け付けました: ') + s.write.success}</Alert>}
      {requests(t('Creation requests', '作成リクエスト'), s.creations)}
      {requests(t('Deletion requests', '削除リクエスト'), s.deletions)}
    </SpaceBetween>
  </Container>;
}
