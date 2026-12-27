import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {lustrePatch,persistent,saveLustreSettings} from './fsx-lustre.mjs';

const compression=['NONE','LZ4'].map(value=>({value,label:value}));

export default function LustreSettings({request,region,file,t,busy,write,onVerified}) {
  const config=file.LustreConfiguration;
  const [edits,setEdits]=useState({}),[status,setStatus]=useState('');
  const active=useRef(null);
  useEffect(()=>()=>active.current?.abort(),[request,region,file]);
  const {changes,errors}=lustrePatch(config,edits);
  const failed=status==='failed'||status==='denied';
  const value=name=>edits[name]??String(config[name]??'');
  function change(name,value) {
    setEdits(current=>({...current,[name]:value}));
    setStatus('');
  }
  async function submit(refresh) {
    if (active.current||busy||!refresh&&(failed||errors.length||!Object.keys(changes).length)) return;
    const release=write();
    if (!release) return;
    const controller=active.current=new AbortController();
    setStatus(refresh?'reading':'saving');
    try {
      const next=await saveLustreSettings(request,region,file,refresh?null:edits,controller.signal);
      if (controller.signal.aborted) return;
      setEdits({});
      setStatus(refresh?'':'saved');
      onVerified(next);
    } catch (error) {
      if (!controller.signal.aborted) setStatus(/^(401|403|AccessDenied)/.test(error.message)?'denied':'failed');
    } finally {
      active.current=null;
      release();
    }
  }
  const input=(key,label,format,example)=><FormField label={label} constraintText={format} errorText={errors.includes(key)?format:undefined}>
    <Input value={value(key)} placeholder={example} disabled={busy||failed} onChange={({detail})=>change(key,detail.value)}/>
  </FormField>;
  return <Container header={<Header variant="h2" description={config.DeploymentType}>{t('Lustre settings','Lustre 設定')}</Header>}>
    <SpaceBetween size="m">
      <Box color="text-body-secondary">{t('The simulator saves these settings. It does not run maintenance or automatic backups, compress files or serve Lustre.',
        'シミュレーターでは設定を保存します。メンテナンス、自動バックアップ、ファイル圧縮、Lustre の配信は行いません。')}</Box>
      {status==='saved'&&<Alert type="success">{t('Lustre settings saved.','Lustre 設定を保存しました。')}</Alert>}
      {failed&&<Alert type="error">{status==='denied'
        ? t('Check your FSx permissions, then refresh the settings.','FSx の権限を確認し、設定を再読み込みしてください。')
        : t('Could not confirm these settings. Refresh and check the saved values before editing.','設定を確認できませんでした。再読み込みして保存内容を確認してから編集してください。')}</Alert>}
      <ColumnLayout columns={2}>
        {input('WeeklyMaintenanceStartTime',t('Weekly maintenance start (UTC)','週次メンテナンス開始時刻 (UTC)'),
          t('Use D:HH:MM, Monday (1) through Sunday (7).','曜日 (月曜 1 ～ 日曜 7) と時刻を D:HH:MM で入力します。'),'2:03:45')}
        <FormField label={t('Data compression','データ圧縮')}>
          <Select options={compression} selectedOption={compression.find(option=>option.value===value('DataCompressionType'))??null}
            placeholder={t('Choose compression','圧縮方式を選択')} disabled={busy||failed}
            onChange={({detail})=>change('DataCompressionType',detail.selectedOption.value)}/>
        </FormField>
        {persistent(config)&&input('DailyAutomaticBackupStartTime',t('Daily backup start (UTC)','毎日のバックアップ開始時刻 (UTC)'),
          t('Use HH:MM in 24-hour time.','24 時間制の HH:MM で入力します。'),'10:30')}
        {persistent(config)&&input('AutomaticBackupRetentionDays',t('Backup retention (days)','バックアップの保持期間 (日)'),
          t('Enter 0–90. Zero disables automatic backups.','0 ～ 90 を入力します。0 で自動バックアップが無効になります。'),'7')}
      </ColumnLayout>
      <SpaceBetween size="xs" direction="horizontal">
        <Button onClick={()=>submit(false)} loading={status==='saving'} disabled={busy||failed||!!errors.length||!Object.keys(changes).length}>
          {t('Save Lustre settings','Lustre 設定を保存')}</Button>
        <Button onClick={()=>submit(true)} loading={status==='reading'} disabled={busy}>
          {t('Reload Lustre settings','Lustre 設定を再読み込み')}</Button>
      </SpaceBetween>
    </SpaceBetween>
  </Container>;
}
