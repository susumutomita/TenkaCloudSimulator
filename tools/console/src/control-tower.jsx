import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {CATALOG, SERVICE, controlOptions, enableInput, enabledRows, hasNext, loadAllControls, operationRows, pageRequest, parseBody, sectionGate, statusType, storeNextToken} from './control-tower.mjs';

const PAGE = 10;

export default function ControlTower({region,request,onPending}) {
  const {t} = useLocale();
  const [rows,setRows] = useState([]);
  const [tokens,setTokens] = useState([]);
  const [index,setIndex] = useState(0);
  const [listError,setListError] = useState(null);
  const [listLoading,setListLoading] = useState(true);
  const [ops,setOps] = useState([]);
  const [opsError,setOpsError] = useState(null);
  const [options,setOptions] = useState([]);
  const [catalogError,setCatalogError] = useState(null);
  const [catalogLoading,setCatalogLoading] = useState(true);
  const [control,setControl] = useState(null);
  const [target,setTarget] = useState('');
  const [parameters,setParameters] = useState('');
  const [writeResult,setWriteResult] = useState(null);
  const [confirm,setConfirm] = useState(null);
  const [busy,setBusy] = useState(false);
  const gates = useRef({list:sectionGate(),ops:sectionGate(),catalog:sectionGate()});
  const controllers = useRef(new Set());
  const alive = useRef(true);
  useEffect(()=>()=>{alive.current=false;for(const c of controllers.current)c.abort();},[]);

  async function call(service,path,input) {
    const controller = new AbortController();
    controllers.current.add(controller);
    try {
      const response = await request(path,{method:'POST',signal:controller.signal,
        headers:{'Content-Type':'application/json','X-Simulator-Service':service,'X-Simulator-Region':region},body:JSON.stringify(input||{})});
      const result = parseBody(await response.text());
      if(!response.ok) throw Error(result.message||result.Message||'HTTP '+response.status);
      return result;
    } finally {controllers.current.delete(controller);}
  }
  async function loadList(page,list) {
    const id = gates.current.list.begin();
    setListLoading(true);
    try {
      const result = await call(SERVICE,'/list-enabled-controls',pageRequest(list,page,PAGE));
      if(!alive.current||!gates.current.list.isCurrent(id)) return;
      setRows(enabledRows(result));setIndex(page);setTokens(storeNextToken(list,page,result.nextToken));setListError(null);
    } catch(error) {if(alive.current&&gates.current.list.isCurrent(id))setListError(error.message);}
    finally {if(alive.current&&gates.current.list.isCurrent(id))setListLoading(false);}
  }
  async function loadOps() {
    const id = gates.current.ops.begin();
    try {
      const result = await call(SERVICE,'/list-control-operations',{maxResults:PAGE});
      if(alive.current&&gates.current.ops.isCurrent(id)){setOps(operationRows(result));setOpsError(null);}
    } catch(error) {if(alive.current&&gates.current.ops.isCurrent(id))setOpsError(error.message);}
  }
  async function loadCatalog() {
    const id = gates.current.catalog.begin();
    try {
      const controls = await loadAllControls(path=>call(CATALOG,path,{}));
      if(alive.current&&gates.current.catalog.isCurrent(id)){setOptions(controlOptions(controls));setCatalogError(null);}
    } catch(error) {if(alive.current&&gates.current.catalog.isCurrent(id))setCatalogError(error.message);}
    finally {if(alive.current&&gates.current.catalog.isCurrent(id))setCatalogLoading(false);}
  }
  useEffect(()=>{loadList(0,[]);loadOps();loadCatalog();},[]);

  async function write(work) {
    if(busy) return;
    setBusy(true);onPending(true);setWriteResult(null);
    try {const message = await work();if(alive.current)setWriteResult({type:'success',message});}
    catch(error) {if(alive.current)setWriteResult({type:'error',message:error.message});}
    finally {if(alive.current){setBusy(false);}onPending(false);}
    loadList(0,[]);loadOps();
  }
  function enable() {
    const built = enableInput({control:control?.value,target,parameters});
    if(built.error){setWriteResult({type:'error',message:t('Check the '+built.error+' value.',built.error+' の値を確認してください。')});return;}
    write(async()=>{const result = await call(SERVICE,'/enable-control',built.input);return t('Control enabled: ','コントロールを有効にしました: ')+result.arn;});
  }
  function disable() {
    const row = confirm;setConfirm(null);
    write(async()=>{await call(SERVICE,'/disable-control',{enabledControlIdentifier:row.arn});return t('Control disabled.','コントロールを無効にしました。');});
  }
  return <Container header={<Header variant="h2" description={t('Enabling a control stores a governance record only: nothing is deployed, enforced or checked for drift. Controls come from the operator-supplied synthetic Control Catalog file.','コントロールを有効にしてもガバナンス記録を保存するだけで、何もデプロイ・強制・ドリフト検査しません。コントロールはオペレーターが用意した合成 Control Catalog ファイルから読み込みます。')}>{t('Enabled controls','有効なコントロール')}</Header>}>
    <SpaceBetween size="m">
      {writeResult&&<Alert type={writeResult.type} dismissible onDismiss={()=>setWriteResult(null)}>{writeResult.message}</Alert>}
      {listError&&<Alert type="error" header={t('Enabled controls could not be listed','有効なコントロールを一覧表示できませんでした')}>{listError}</Alert>}
      <Table loading={listLoading} loadingText={t('Loading enabled controls','有効なコントロールを読み込み中')} items={rows} trackBy="arn"
        empty={t('No enabled controls in this Region.','このリージョンに有効なコントロールはありません。')}
        header={<Header counter={'('+rows.length+')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={listLoading||index===0} onClick={()=>loadList(index-1,tokens)}>{t('Previous','前へ')}</Button>
          <Button disabled={listLoading||!hasNext(tokens,index)} onClick={()=>loadList(index+1,tokens)}>{t('Next','次へ')}</Button></SpaceBetween>}>{t('Enabled controls','有効なコントロール')}</Header>}
        columnDefinitions={[
          {id:'control',header:t('Control','コントロール'),minWidth:280,cell:row=>row.control},
          {id:'target',header:t('Organizational unit','組織単位'),minWidth:320,cell:row=>row.target},
          {id:'status',header:t('Status','状態'),minWidth:130,cell:row=><StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
          {id:'drift',header:t('Drift','ドリフト'),minWidth:110,cell:row=>row.drift},
          {id:'arn',header:t('Enabled control ARN','有効なコントロールの ARN'),minWidth:320,cell:row=>row.arn},
          {id:'actions',header:t('Actions','操作'),minWidth:120,cell:row=><Button disabled={busy} onClick={()=>setConfirm(row)}>{t('Disable','無効化')}</Button>}
        ]}/>
      <Header variant="h3">{t('Enable a control','コントロールを有効化')}</Header>
      <FormField label={t('Control','コントロール')} description={options.length===0&&!catalogLoading&&!catalogError?t('The operator supplied no Control Catalog file, so no control can be enabled.','オペレーターが Control Catalog ファイルを用意していないため、有効化できるコントロールはありません。'):undefined}
        errorText={catalogError?t('The controls could not be loaded: ','コントロールを読み込めませんでした: ')+catalogError:undefined}>
        <Select selectedOption={control} options={options} disabled={busy||options.length===0} statusType={catalogLoading?'loading':'finished'} placeholder={t('Choose a control','コントロールを選択')}
          onChange={({detail})=>setControl(detail.selectedOption)}/></FormField>
      <FormField label={t('Organizational unit ARN','組織単位の ARN')} constraintText={t('An OU of the local AWS Organizations organization, for example arn:aws:organizations::000000000000:ou/o-.../ou-...','ローカルの AWS Organizations の OU。例: arn:aws:organizations::000000000000:ou/o-.../ou-...')}>
        <Input value={target} disabled={busy} onChange={({detail})=>setTarget(detail.value)}/></FormField>
      <FormField label={t('Parameters (optional)','パラメーター (任意)')} constraintText={t('A JSON object whose members are parameter names of the control','コントロールのパラメーター名をメンバーとする JSON オブジェクト')}>
        <Textarea value={parameters} disabled={busy} onChange={({detail})=>setParameters(detail.value)}/></FormField>
      <Button variant="primary" disabled={busy||!control||!target} onClick={enable}>{t('Enable control','コントロールを有効化')}</Button>
      {opsError&&<Alert type="error" header={t('Control operations could not be listed','コントロール操作を一覧表示できませんでした')}>{opsError}</Alert>}
      <Table items={ops} trackBy="id" empty={t('No control operations in the last 90 days.','過去 90 日間のコントロール操作はありません。')}
        header={<Header counter={'('+ops.length+')'} description={t('The newest operations of this Region','このリージョンの最新の操作')}>{t('Recent operations','最近の操作')}</Header>}
        columnDefinitions={[
          {id:'type',header:t('Type','種類'),minWidth:200,cell:row=>row.type},
          {id:'status',header:t('Status','状態'),minWidth:130,cell:row=><StatusIndicator type={statusType(row.status)}>{row.status}</StatusIndicator>},
          {id:'control',header:t('Control','コントロール'),minWidth:280,cell:row=>row.control},
          {id:'at',header:t('Time','時刻'),minWidth:220,cell:row=>row.at},
          {id:'id',header:t('Operation ID','操作 ID'),minWidth:300,cell:row=>row.id}
        ]}/>
    </SpaceBetween>
    <Modal visible={!!confirm} onDismiss={()=>setConfirm(null)} closeAriaLabel={t('Close','閉じる')} header={t('Disable control','コントロールを無効化')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={()=>setConfirm(null)}>{t('Cancel','キャンセル')}</Button>
        <Button variant="primary" onClick={disable}>{t('Disable','無効化')}</Button></SpaceBetween>}>
      {confirm&&confirm.arn}
    </Modal>
  </Container>;
}
