import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {accessCall,accessorProblem,spaceRoles} from './repostspace-access.mjs';

export default function RePostAccess({request,region,spaceId,busy,write,t}) {
  const [view,setView] = useState({admins:[],rows:[]});
  const [loading,setLoading] = useState(true);
  const [error,setError] = useState('');
  const [revision,setRevision] = useState(0);
  const [admin,setAdmin] = useState('');
  const [accessor,setAccessor] = useState('');
  const [role,setRole] = useState(spaceRoles[1]);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(),[]);
  useEffect(() => {
    const controller = new AbortController();
    setError(''); setLoading(true);
    accessCall(request,region,'GetSpace',spaceId,{},controller.signal)
      .then(next => {if (!controller.signal.aborted) setView(next);})
      .catch(e => {if (!controller.signal.aborted) setError(e.message);})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  },[request,region,spaceId,revision]);
  async function change(operation,input,done) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setError('');
    try {
      await accessCall(request,region,operation,spaceId,input,controller.signal);
      if (!controller.signal.aborted) {done?.(); setRevision(value => value+1);}
    } catch (e) {
      if (!controller.signal.aborted) setError(e.message);
    } finally {
      pending.current = null; release();
    }
  }
  const problem = value => value && {empty:'',long:t('At most 128 characters.','128文字以内にしてください。'),
    space:t('No white space or control characters.','空白と制御文字は使えません。')}[accessorProblem(value)];
  const disabled = loading || busy;
  return <SpaceBetween size="m">
    {error && <Alert type="error">{error}</Alert>}
    <Alert type="info">{t('Access records are stored on the space. They are not used to authorize callers: IAM evaluation of the calling principal against the space ARN is the boundary, and no invitation email is sent.',
      'アクセス記録はスペースに保存されるだけで、呼び出し元の認可には使われません。境界はスペース ARN に対する IAM 評価で、招待メールは送信されません。')}</Alert>
    <Table items={view.admins.map(id => ({id}))} trackBy="id" loading={loading}
      empty={<Box>{t('No administrators are registered.','登録された管理者はいません。')}</Box>}
      header={<Header variant="h2" actions={<Button iconName="refresh" disabled={disabled}
        ariaLabel={t('Refresh access records','アクセス記録を再読み込み')} onClick={() => setRevision(value => value+1)}/>}>
        {t('Administrators','管理者')}</Header>}
      columnDefinitions={[
        {id:'id',header:t('Administrator ID','管理者 ID'),minWidth:200,cell:item => item.id},
        {id:'remove',header:t('Actions','操作'),minWidth:120,cell:item => <Button disabled={disabled}
          ariaLabel={t('Deregister ','登録解除: ')+item.id} onClick={() => change('DeregisterAdmin',{adminId:item.id})}>{t('Deregister','登録解除')}</Button>}]}/>
    <FormField label={t('Administrator ID','管理者 ID')} errorText={problem(admin)}
      secondaryControl={<Button disabled={disabled || !admin || !!accessorProblem(admin)}
        onClick={() => change('RegisterAdmin',{adminId:admin},() => setAdmin(''))}>{t('Register administrator','管理者を登録')}</Button>}>
      <Input value={admin} onChange={e => setAdmin(e.detail.value)} disabled={disabled}/>
    </FormField>
    <Table items={view.rows} trackBy="accessorId" loading={loading}
      empty={<Box>{t('No roles are granted.','付与されたロールはありません。')}</Box>}
      header={<Header variant="h2">{t('Roles','ロール')}</Header>}
      columnDefinitions={[
        {id:'accessor',header:t('Accessor ID','アクセサー ID'),minWidth:200,cell:item => item.accessorId},
        {id:'roles',header:t('Roles','ロール'),minWidth:200,cell:item => item.roles.join(', ')}]}/>
    <FormField label={t('Accessor ID','アクセサー ID')} errorText={problem(accessor)}>
      <Input value={accessor} onChange={e => setAccessor(e.detail.value)} disabled={disabled}/>
    </FormField>
    <FormField label={t('Role','ロール')}>
      <Select selectedOption={{value:role,label:role}} disabled={disabled} onChange={e => setRole(e.detail.selectedOption.value)}
        options={spaceRoles.map(value => ({value,label:value}))}/>
    </FormField>
    <SpaceBetween size="xs" direction="horizontal">
      <Button disabled={disabled || !accessor || !!accessorProblem(accessor)}
        onClick={() => change('BatchAddRole',{accessorIds:[accessor],role},() => setAccessor(''))}>{t('Grant role','ロールを付与')}</Button>
      <Button disabled={disabled || !accessor || !!accessorProblem(accessor)}
        onClick={() => change('BatchRemoveRole',{accessorIds:[accessor],role},() => setAccessor(''))}>{t('Revoke role','ロールを取り消す')}</Button>
    </SpaceBetween>
  </SpaceBetween>;
}
