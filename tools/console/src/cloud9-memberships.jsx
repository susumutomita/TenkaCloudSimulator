import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {cloud9MembershipCall} from './cloud9-memberships.mjs';

export default function Cloud9Memberships({request, region, environmentId, busy, write, t}) {
  const [members,setMembers] = useState([]);
  const [sharedOnly,setSharedOnly] = useState(true);
  const [revision,setRevision] = useState(0);
  const [loading,setLoading] = useState(true);
  const [error,setError] = useState('');
  const [arn,setArn] = useState('');
  const [permission,setPermission] = useState('read-only');
  const [confirm,setConfirm] = useState('');
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setMembers([]); setError(''); setLoading(true); setConfirm('');
    async function load() {
      const records = [], tokens = new Set(), seen = new Set();
      let token;
      do {
        const input = sharedOnly ? {permissions:['read-only','read-write']} : {};
        if (token) input.nextToken = token;
        const page = await cloud9MembershipCall(request,region,environmentId,'DescribeEnvironmentMemberships',input,controller.signal);
        for (const row of page.memberships) {
          if (seen.has(row.userArn) || records.length >= 101) throw Error('Invalid Cloud9 membership page.');
          seen.add(row.userArn); records.push(row);
        }
        token = page.nextToken;
        if (token !== undefined && (typeof token !== 'string' || !token || !page.memberships.length || tokens.has(token)))
          throw Error('Invalid Cloud9 continuation token.');
        tokens.add(token);
      } while (token);
      if (!controller.signal.aborted) setMembers(records);
    }
    load().catch(e => {if (!controller.signal.aborted) setError(e.message);})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request,region,environmentId,sharedOnly,revision]);

  async function change(operation,userArn,permissions) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setError('');
    try {
      const input = {userArn};
      if (permissions) input.permissions = permissions;
      await cloud9MembershipCall(request,region,environmentId,operation,input,controller.signal);
      if (!controller.signal.aborted) {
        setArn(''); setConfirm(''); setRevision(value => value+1);
      }
    } catch (e) {
      if (!controller.signal.aborted) setError(e.message);
    } finally {
      pending.current = null; release();
    }
  }
  const disabled = loading || busy;
  const permissions = ['read-only','read-write'].map(value => ({value,label:value}));
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    <Table items={members} trackBy="userArn" loading={loading}
      empty={<Box>{t('No members match this view.','該当するメンバーはいません。')}</Box>}
      header={<Header variant="h2" actions={<Button iconName="refresh" disabled={disabled}
        ariaLabel={t('Refresh memberships','メンバーを再読み込み')} onClick={() => setRevision(value => value+1)}/>} >
        {t('Environment members','環境メンバー')}</Header>}
      filter={<Checkbox checked={sharedOnly} disabled={disabled} onChange={e => setSharedOnly(e.detail.checked)}>
        {t('Show shared members only','共有メンバーのみ表示')}</Checkbox>}
      columnDefinitions={[
        {id:'arn',header:t('Member ARN','メンバー ARN'),cell:row => row.userArn},
        {id:'id',header:t('User ID','ユーザー ID'),cell:row => row.userId},
        {id:'permission',header:t('Permissions','権限'),cell:row => row.permissions},
        {id:'actions',header:t('Actions','操作'),cell:row => row.permissions !== 'owner' && <SpaceBetween direction="horizontal" size="xs">
          {confirm === row.userArn ? <>
            <Button disabled={disabled} onClick={() => change('DeleteEnvironmentMembership',row.userArn)}>{t('Confirm removal','削除を確定')}</Button>
            <Button disabled={disabled} onClick={() => setConfirm('')}>{t('Cancel','キャンセル')}</Button>
          </> : <>
            <Button disabled={disabled} onClick={() => change('UpdateEnvironmentMembership',row.userArn,row.permissions === 'read-only' ? 'read-write' : 'read-only')}>
              {row.permissions === 'read-only' ? t('Allow writes','書き込みを許可') : t('Make read-only','読み取り専用に変更')}</Button>
            <Button disabled={disabled} onClick={() => setConfirm(row.userArn)}>{t('Remove','削除')}</Button>
          </>}
        </SpaceBetween>},
      ]}
      footer={<form onSubmit={e => {e.preventDefault(); change('CreateEnvironmentMembership',arn.trim(),permission);}}>
        <SpaceBetween size="s">
          <FormField label={t('Local STS session ARN','ローカル STS セッション ARN')} controlId="cloud9-invite-arn">
            <Input value={arn} disabled={busy} onChange={e => setArn(e.detail.value)}/>
          </FormField>
          <FormField label={t('Membership permissions','メンバーの権限')} controlId="cloud9-invite-permission">
            <Select selectedOption={{value:permission,label:permission}} options={permissions} disabled={busy} onChange={e => setPermission(e.detail.selectedOption.value)}/>
          </FormField>
          <Button formAction="submit" disabled={disabled || !arn.trim()}>{t('Add member','メンバーを追加')}</Button>
        </SpaceBetween>
      </form>}/>
  </SpaceBetween>;
}
