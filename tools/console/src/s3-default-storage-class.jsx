import React, {useEffect,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import RadioGroup from '@cloudscape-design/components/radio-group';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {defaultStorageClassBody,defaultStorageClassPath,savedDefaultStorageClass} from './s3-default-storage-class.mjs';

async function readSaved(request,path,signal){
  const reply=await request(path,{method:'GET',redirect:'error',signal});
  const body=await reply.text();
  const value=reply.status===200 && body.length<=4096 && !/<!(?:DOCTYPE|ENTITY)\b/i.test(body)
    ? savedDefaultStorageClass(new DOMParser().parseFromString(body,'application/xml')) : null;
  if(!value)throw Error('The saved default storage class could not be read.');
  return value;
}

export default function S3DefaultStorageClass({bucket,request,disabled=false,onSaving}){
  const {t}=useLocale();
  const path=defaultStorageClassPath(bucket);
  const [saved,setSaved]=useState(null),[draft,setDraft]=useState(''),[editing,setEditing]=useState(false),
    [loading,setLoading]=useState(true),[saving,setSaving]=useState(false),[error,setError]=useState(''),[message,setMessage]=useState('');
  const labels={STANDARD:t('Standard','標準'),INTELLIGENT_TIERING:t('Intelligent-Tiering','Intelligent-Tiering')};
  useEffect(()=>{
    setSaved(null);setEditing(false);setMessage('');setError('');setLoading(true);
    if(!path){setLoading(false);setError(t('Default storage class could not be read.','デフォルトのストレージクラスを読み取れませんでした。'));return;}
    const controller=new AbortController();
    readSaved(request,path,controller.signal).then(value=>{if(!controller.signal.aborted)setSaved(value)})
      .catch(e=>{if(!controller.signal.aborted)setError(e.message)})
      .finally(()=>{if(!controller.signal.aborted)setLoading(false)});
    return ()=>controller.abort();
  },[path,request]);
  async function save(){
    const body=defaultStorageClassBody(draft);
    if(disabled||saving||!body)return;
    setSaving(true);onSaving?.(true);setError('');setMessage('');
    try{
      // The operation requires a body checksum, as SDKs send for it.
      const digest=await crypto.subtle.digest('SHA-256',new TextEncoder().encode(body));
      const checksum=btoa(String.fromCharCode(...new Uint8Array(digest)));
      await request(path,{method:'PUT',body,headers:{'Content-Type':'application/xml','x-amz-checksum-sha256':checksum}});
      // Show the value the simulator saved, not the value the form sent.
      const value=await readSaved(request,path);
      setSaved(value);setEditing(false);
      setMessage(value===draft?t('Default storage class saved.','デフォルトのストレージクラスを保存しました。'):t('The saved value differs from your selection.','保存された値が選択と異なります。'));
    }catch(e){setError(e.message)}finally{setSaving(false);onSaving?.(false)}
  }
  const title=t('Default storage class','デフォルトのストレージクラス');
  const actions=editing
    ? <SpaceBetween direction="horizontal" size="xs"><Button disabled={saving} onClick={()=>{setEditing(false);setError('')}}>{t('Cancel','キャンセル')}</Button><Button variant="primary" disabled={disabled||!defaultStorageClassBody(draft)} loading={saving} onClick={save}>{t('Save changes','変更を保存')}</Button></SpaceBetween>
    // Other Properties sections also have an Edit button; this one names its section.
    : <Button ariaLabel={t('Edit default storage class','デフォルトのストレージクラスを編集')} disabled={loading||disabled||!saved}
      onClick={()=>{setDraft(saved);setEditing(true);setMessage('');setError('')}}>{t('Edit','編集')}</Button>;
  return <section aria-label={title}>
    <Container header={<Header variant="h2" actions={actions} description={t('Objects written later without a storage class use this class. A storage class on the request takes precedence.','以降にストレージクラスを指定せずに書き込むオブジェクトにこのクラスが使われます。リクエストで指定したストレージクラスが優先されます。')}>{title}</Header>}>
      <SpaceBetween size="m">
        {error&&<Alert type="error">{error}</Alert>}
        {message&&<Alert type="success">{message}</Alert>}
        {loading ? <StatusIndicator type="loading">{t('Reading default storage class','デフォルトのストレージクラスを読み込み中')}</StatusIndicator>
          : editing ? <FormField label={title}><RadioGroup value={draft} onChange={({detail})=>setDraft(detail.value)} items={[
              {value:'STANDARD',label:labels.STANDARD},
              {value:'INTELLIGENT_TIERING',label:labels.INTELLIGENT_TIERING}]}/></FormField>
          : saved ? <KeyValuePairs columns={1} items={[{label:title,value:labels[saved]+' ('+saved+')'}]}/> : null}
        <Alert type="info">{t('Changing the default does not change existing objects or multipart uploads that have already started. The class is a saved label: lifecycle transitions, access tiers, retrieval and pricing are not simulated.','デフォルトを変更しても、既存のオブジェクトと開始済みのマルチパートアップロードは変わりません。クラスは保存されるラベルで、ライフサイクルの移行、アクセス階層、取り出し、料金は再現しません。')}</Alert>
      </SpaceBetween>
    </Container>
  </section>;
}
