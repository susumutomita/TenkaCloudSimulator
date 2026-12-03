import React, {useEffect, useId, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';

const billing = count => ({userCountBilling:{userCount:count}});
const count = billingInfo => billingInfo.userCountBilling.userCount;

export default function LicenseManager({scope,request}) {
  const {t}=useLocale();
  const id=useId();
  const [region,setRegion]=useState(scope.regions.includes('us-central1')?'us-central1':scope.regions[0]);
  const [rows,setRows]=useState([]);
  const [mode,setMode]=useState('list');
  const [selected,setSelected]=useState(null);
  const [name,setName]=useState('');
  const [display,setDisplay]=useState('');
  const [product,setProduct]=useState(scope.products[0]);
  const [qty,setQty]=useState('1');
  const [confirmed,setConfirmed]=useState(false);
  const [busy,setBusy]=useState(false);
  const [error,setError]=useState('');
  const [notice,setNotice]=useState('');
  const active=useRef(null);
  const parent='projects/'+scope.project+'/locations/'+region;
  const collection=parent+'/configurations';

  async function call(controller,path,method='GET',body) {
    const response=await request(scope.endpoint+'/'+path,{method,signal:controller.signal,
      ...(body===undefined?{}:{headers:{'Content-Type':'application/json'},body:JSON.stringify(body)})});
    const data=await response.json();
    if (!response.ok) throw Error(data?.error?.message||('HTTP '+response.status));
    return data;
  }
  async function refresh(controller) {
    const data=await call(controller,collection+'?pageSize=100');
    if (!Array.isArray(data.configurations)||data.nextPageToken) throw Error(t('Unexpected configuration list.','構成リストが正しくありません。'));
    if(active.current===controller)setRows(data.configurations);
    return data.configurations;
  }
  async function perform(action) {
    if(active.current) return;
    const controller=new AbortController();
    active.current=controller;setBusy(true);setError('');setNotice('');
    try {await action(controller);}
    catch(err){if(active.current===controller && !controller.signal.aborted)setError(err.message);}
    finally {if(active.current===controller){active.current=null;setBusy(false);}}
  }
  useEffect(()=>{
    setMode('list');setRows([]);setSelected(null);
    perform(refresh);
    return ()=>{active.current?.abort();active.current=null;};
  },[parent]);
  function form(item) {
    setSelected(item);setName(item?.name.split('/').pop()||'');
    setDisplay(item?.displayName||'');setProduct(item?.product.split('/').pop()||scope.products[0]);
    setQty(String(item?count(item.nextBillingInfo):1));setConfirmed(false);setError('');setNotice('');
    setMode(item?'update':'create');
  }
  async function save(event) {
    event.preventDefault();
    await perform(async controller=>{
      const n=Number(qty);
      if(!Number.isInteger(n)||n<1||n>5000) throw Error(t('Choose a license count from 1 to 5000.','ライセンス数は 1 から 5000 の範囲で指定します。'));
      const target=collection+'/'+name;
      const verb=mode==='delete'?'delete':mode==='create'?'create':'update';
      let op;
      if(verb==='create'){
        op=await call(controller,collection+'?configurationId='+encodeURIComponent(name),'POST',
          {displayName:display,product:parent+'/products/'+product,licenseType:'LICENSE_TYPE_PER_MONTH_PER_USER',currentBillingInfo:billing(n),nextBillingInfo:billing(n)});
      }else if(verb==='update'){
        op=await call(controller,target+'?updateMask=displayName%2CnextBillingInfo','PATCH',{displayName:display,nextBillingInfo:billing(n)});
      }else{op=await call(controller,target,'DELETE');}
      const prefix=parent+'/operations/';
      if(typeof op.name!=='string'||!op.name.startsWith(prefix)||!/^op-[a-f0-9]{32}$/.test(op.name.slice(prefix.length)))throw Error(t('Unexpected operation name.','オペレーション名が正しくありません。'));
      const final=await call(controller,op.name);
      const type='type.googleapis.com/'+(verb==='delete'?'google.protobuf.Empty':'google.cloud.licensemanager.v1.Configuration');
      if(!final.done||final.name!==op.name||final.metadata?.target!==target||final.metadata?.verb!==verb||final.response?.['@type']!==type){
        throw Error(t('The operation has no confirmed local result.','オペレーションの結果を確認できません。'));
      }
      if(verb!=='delete'){
        const saved=await call(controller,target);
        if(saved.name!==target||saved.displayName!==display||count(saved.nextBillingInfo)!==n)throw Error(t('The saved configuration differs from the request.','保存された構成が要求と異なります。'));
      }
      const stored=await refresh(controller);
      if(verb==='delete' && stored.some(item=>item.name===target))throw Error(t('The configuration is still present.','構成がまだ存在します。'));
      // This console owns this completed receipt and has already verified it against the native result.
      await call(controller,op.name,'DELETE');
      if(active.current===controller){setMode('list');setSelected(null);setNotice(verb==='delete'?t('Configuration deleted.','構成を削除しました。'):t('Configuration saved.','構成を保存しました。'));}
    });
  }
  const named=t('License Manager','ライセンス マネージャー');
  return <section className="gcp-storage" aria-labelledby={id+'-title'}>
    <header className="gcp-storage-header"><h1 id={id+'-title'} className="gcp-storage-title">{named}</h1>
      <a className="gcp-storage-link" href={scope.reference}>{t('API reference','API リファレンス')}</a></header>
    <p>{t('Project','プロジェクト')} {scope.project}</p>
    <label>{t('Location','ロケーション')} <select aria-label={t('Location','ロケーション')} value={region} disabled={busy} onChange={e=>setRegion(e.target.value)}>
      {scope.regions.map(r=><option key={r}>{r}</option>)}</select></label>
    {error&&<p className="gcp-storage-error" role="alert">{error}</p>}{notice&&<p className="gcp-storage-notice" role="status">{notice}</p>}
    {mode==='list'?<>
      <div className="gcp-storage-toolbar"><h2>{t('License configurations','ライセンス構成')}</h2><button className="gcp-storage-primary" disabled={busy} onClick={()=>form(null)}>{t('Create license configuration','ライセンス構成を作成')}</button></div>
      <div className="gcp-storage-table-scroll" role="region" aria-label={t('License configurations','ライセンス構成')} tabIndex={0}>
      <table className="gcp-storage-table"><thead><tr><th>{t('Name','名前')}</th><th>{t('Product','製品')}</th><th>{t('Current licenses','今月のライセンス')}</th><th>{t('Next month','翌月')}</th></tr></thead>
      <tbody>{rows.map(r=><tr key={r.name}><th scope="row"><button className="gcp-storage-link" disabled={busy} onClick={()=>form(r)}>{r.displayName}</button></th><td>{r.product.split('/').pop()}</td>
        <td>{count(r.currentBillingInfo)}</td><td>{count(r.nextBillingInfo)}</td></tr>)}</tbody></table></div>
      {!busy&&rows.length===0&&<p>{t('No license configurations in this location.','このロケーションにライセンス構成はありません。')}</p>}
    </>:<form className="gcp-storage-form" onSubmit={save} aria-busy={busy}>
      <h2>{mode==='create'?t('Create license configuration','ライセンス構成を作成'):mode==='delete'?t('Delete configuration','構成を削除'):t('Edit configuration','構成を編集')}</h2>
      <fieldset disabled={busy}><legend>{mode==='delete'?display:t('Configuration details','構成の詳細')}</legend>
        {mode==='delete'?<p>{t('Delete this saved regional configuration?','このリージョンに保存されている構成を削除しますか？')}</p>:<>
          <label>{t('Configuration ID','構成 ID')}<input value={name} onChange={e=>setName(e.target.value)} required disabled={mode!=='create'} pattern="[a-z][a-z0-9\-]{0,61}[a-z0-9]|[a-z]"/></label>
          <label>{t('Name','名前')}<input value={display} onChange={e=>setDisplay(e.target.value)} required maxLength={128}/></label>
          <label>{t('Product','製品')}<select aria-label={t('Product','製品')} value={product} onChange={e=>setProduct(e.target.value)} disabled={mode!=='create'}>{scope.products.map(p=><option key={p}>{p}</option>)}</select></label>
          <label>{t('Number of licenses','ライセンス数')}<input type="number" min="1" max="5000" step="1" value={qty} onChange={e=>setQty(e.target.value)} required/></label>
          <p>{t('Increases apply now. Reductions apply next calendar month.','増加は即時、削減は翌月に適用されます。')}</p>
          {mode==='create'&&<label><input type="checkbox" checked={confirmed} onChange={e=>setConfirmed(e.target.checked)} required/>{t('Confirm the local product, location and count','ローカルの製品・ロケーション・数量を確認')}</label>}
        </>}
        <div className="gcp-storage-actions"><button type="submit" className="gcp-storage-primary" disabled={mode==='create'&&!confirmed}>{mode==='create'?t('Create','作成'):mode==='delete'?t('Confirm deletion','削除を確認'):t('Save changes','変更を保存')}</button>
          <button type="button" onClick={()=>{setMode('list');setError('');}}>{t('Cancel','キャンセル')}</button>
          {mode==='update'&&selected&&<button type="button" onClick={()=>setMode('delete')}>{t('Delete configuration','構成を削除')}</button>}</div>
      </fieldset>
    </form>}
  </section>;
}
