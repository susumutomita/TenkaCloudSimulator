import React,{useEffect,useId,useMemo,useRef,useState} from 'react';
import {useLocale} from './i18n.jsx';
import {computeGlobalOperations} from './gcp-compute-operations.mjs';

const time=value=><time dateTime={value}>{value}</time>;
const literal=value=><code style={{overflowWrap:'anywhere'}}>{value}</code>;

export default function GCPComputeGlobalOperations({request,project,descriptor,onClose}) {
  const {t}=useLocale(), title=useId();
  const api=useMemo(()=>computeGlobalOperations(request,project,descriptor),[request,project,descriptor]);
  const [page,setPage]=useState(null),[detail,setDetail]=useState(null);
  const pending=useRef(null), heading=useRef(null);
  const currentPage=page?.api===api?page:null, currentDetail=detail?.api===api?detail:null;
  function cancel() {pending.current?.abort();pending.current=null;}
  function start() {cancel();const next=new AbortController();pending.current=next;return next;}
  const live=handle=>pending.current===handle&&!handle.signal.aborted;
  async function load(history=['']) {
    const handle=start(), state={api,history};
    setDetail(null);setPage({...state,status:'loading'});
    try {
      const result=await api.list(history.at(-1),handle.signal);
      if(result.nextPageToken&&history.includes(result.nextPageToken))throw Error('Repeated page token.');
      if(live(handle))setPage({...state,...result,status:'ready'});
    }catch {
      if(live(handle))setPage({...state,status:'error'});
    }
  }
  async function inspect(name) {
    const handle=start(), state={api,name};
    setDetail({...state,status:'loading'});
    try {
      const result=await api.get(name,handle.signal);
      if(live(handle))setDetail({...state,result,status:'ready'});
    }catch {
      if(live(handle))setDetail({...state,status:'error'});
    }
  }
  useEffect(()=>{load();return cancel;},[api]);
  useEffect(()=>{heading.current?.focus();},[Boolean(currentDetail)]);
  const pageIndex=currentPage?.history.length||1;
  const value=currentDetail?.result;
  return <section className="gcp-storage" aria-labelledby={title}>
    <div className="gcp-storage-toolbar">
      <h1 id={title} ref={heading} tabIndex={-1} className="gcp-storage-title">{currentDetail
        ? t('Global operation details','グローバル オペレーションの詳細')
        : t('Global operations','グローバル オペレーション')}</h1>
      <button type="button" onClick={onClose}>{t('Back to resources','リソースに戻る')}</button>
      {currentDetail
        ? <button type="button" onClick={()=>{cancel();setDetail(null);}}>{t('Back to operation list','オペレーション一覧に戻る')}</button>
        : <button type="button" disabled={!currentPage||currentPage.status==='loading'} onClick={()=>load()}>
            {t('Refresh global operations','グローバル オペレーションを更新')}</button>}
    </div>
    <p className="gcp-storage-limits">{t('Saved configuration changes in the Global scope only. Status does not indicate a running VM, network traffic, or an active connection.',
      'グローバル スコープに保存された構成変更のみ表示します。ステータスは VM の稼働、ネットワーク通信、接続状態を示しません。')}</p>
    {currentDetail ? <>
      <h2>{literal(currentDetail.name)}</h2>
      {currentDetail.status==='loading' && <p role="status">{t('Loading saved operation…','保存済みのオペレーションを読み込み中…')}</p>}
      {currentDetail.status==='error' && <p role="alert" className="gcp-storage-error">{t('Could not read this global operation.','このグローバル オペレーションを読み取れませんでした。')}</p>}
      {value && <dl className="gcp-storage-metadata">
        <dt>{t('Operation ID','オペレーション ID')}</dt><dd>{literal(value.id)}</dd>
        <dt>{t('Type','種類')}</dt><dd>{value.operationType}</dd>
        <dt>{t('Status','ステータス')}</dt><dd>{value.status}</dd>
        <dt>{t('Target','対象')}</dt><dd>{literal(value.targetLink)}</dd>
        {value.targetId && <><dt>{t('Target ID','対象 ID')}</dt><dd>{literal(value.targetId)}</dd></>}
        <dt>{t('Requested','リクエスト日時')}</dt><dd>{time(value.insertTime)}</dd>
        {value.startTime && <><dt>{t('Started','開始日時')}</dt><dd>{time(value.startTime)}</dd></>}
        {value.endTime && <><dt>{t('Ended','終了日時')}</dt><dd>{time(value.endTime)}</dd></>}
      </dl>}
    </> : <>
      {(!currentPage||currentPage.status==='loading') && <p role="status">{t('Loading global operations…','グローバル オペレーションを読み込み中…')}</p>}
      {currentPage?.status==='error' && <p role="alert" className="gcp-storage-error">{t('Could not read global operations.','グローバル オペレーションを読み取れませんでした。')}</p>}
      {currentPage?.status==='ready' && <>
        <div className="gcp-storage-table-scroll">
          <table className="gcp-catalog-table">
            <caption>{t('Saved global operations','保存済みのグローバル オペレーション')}</caption>
            <thead><tr>{[t('Operation','オペレーション'),t('Type','種類'),t('Target','対象'),t('Status','ステータス')]
              .map(label=><th key={label} scope="col">{label}</th>)}</tr></thead>
            <tbody>{currentPage.items.length?currentPage.items.map(item=><tr key={item.name}>
              <td><button type="button" className="gcp-storage-name" onClick={()=>inspect(item.name)}>{item.name}</button></td>
              <td>{item.operationType}</td><td>{literal(item.target)}</td><td>{item.status}</td>
            </tr>):<tr><td colSpan="4">{t('No saved global operations.','保存済みのグローバル オペレーションはありません。')}</td></tr>}</tbody>
          </table>
        </div>
        <nav className="gcp-storage-pagination" aria-label={t('Global operations pages','グローバル オペレーションのページ')}>
          <button type="button" disabled={pageIndex===1} onClick={()=>load(currentPage.history.slice(0,-1))}>{t('Previous page','前のページ')}</button>
          <span>{t('Page','ページ')} {pageIndex}</span>
          <button type="button" disabled={!currentPage.nextPageToken}
            onClick={()=>load([...currentPage.history,currentPage.nextPageToken])}>{t('Next page','次のページ')}</button>
        </nav>
      </>}
    </>}
  </section>;
}
