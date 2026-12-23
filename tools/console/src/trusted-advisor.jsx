import React, {useEffect, useRef, useState} from 'react';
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
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {REASON_CODES, REGION, SERVICE, checkRows, exclusionFailure, exclusionInput, hasNext, lifecycleInput, lifecycleTargets, listPath,
  parseBody, recommendationPath, recommendationRows, resourceRows, selectionLoader, statusType, storeNextToken} from './trusted-advisor.mjs';

const PAGE = 10;

// usePager keeps one paged list with its own error state and request.
function usePager(call, base, rowsOf) {
  const [rows,setRows] = useState([]);
  const [tokens,setTokens] = useState([]);
  const [index,setIndex] = useState(0);
  const [loading,setLoading] = useState(false);
  const [error,setError] = useState(null);
  const controller = useRef(null);
  async function load(page,list) {
    if(controller.current) controller.current.abort();
    const mine = new AbortController();
    controller.current = mine;setLoading(true);
    try {
      const result = await call('GET',listPath(base,list,page,PAGE),undefined,mine.signal);
      if(controller.current!==mine) return;
      setRows(rowsOf(result));setIndex(page);setTokens(storeNextToken(list,page,result.nextToken));setError(null);
    } catch(e) {
      if(controller.current===mine&&!mine.signal.aborted) setError(e.message);
    } finally {
      if(controller.current===mine){controller.current=null;setLoading(false);}
    }
  }
  useEffect(()=>()=>{if(controller.current)controller.current.abort();},[]);
  return {rows,tokens,index,loading,error,load,reload:()=>load(index,tokens)};
}

export default function TrustedAdvisor({request,onPending}) {
  const {t} = useLocale();
  async function call(method,path,body,signal) {
    const response = await request(path,{method,signal,headers:{'Content-Type':'application/json','X-Simulator-Service':SERVICE,'X-Simulator-Region':REGION},
      body:body===undefined?undefined:JSON.stringify(body)});
    const result = parseBody(await response.text());
    if(!response.ok) throw Error(result.message||result.Message||'HTTP '+response.status);
    return result;
  }
  const recs = usePager(call,'/v1/recommendations',recommendationRows);
  const checks = usePager(call,'/v1/checks',checkRows);
  const loader = useRef(selectionLoader());
  const [selected,setSelected] = useState(null);
  const [detail,setDetail] = useState(null);
  const [detailError,setDetailError] = useState(null);
  const [detailLoading,setDetailLoading] = useState(false);
  const [writeError,setWriteError] = useState(null);
  const [notice,setNotice] = useState(null);
  const [writing,setWriting] = useState(false);
  const [target,setTarget] = useState(null);
  const [code,setCode] = useState(null);
  const [reason,setReason] = useState('');
  useEffect(()=>{recs.load(0,[]);checks.load(0,[]);return ()=>loader.current.clear();},[]);

  // loadDetail reads one recommendation and a page of its resources. A load
  // for a selection that is no longer current is aborted or dropped.
  async function loadDetail(arn,page,tokens) {
    setDetailLoading(true);
    const outcome = await loader.current.load(arn,async signal=>{
      const got = await call('GET',recommendationPath(arn),undefined,signal);
      const resources = await call('GET',listPath(recommendationPath(arn,'/resources'),tokens,page,PAGE),undefined,signal);
      return {arn,recommendation:got.recommendation,resources:resourceRows(resources),index:page,tokens:storeNextToken(tokens,page,resources.nextToken)};
    });
    if(outcome.stale) return;
    setDetailLoading(false);
    if(outcome.error) {setDetailError(outcome.error.message);return;}
    setDetail(outcome.result);setDetailError(null);
  }
  function select(row) {
    // The previous selection's detail and form are cleared at once.
    setSelected(row);setDetail(null);setDetailError(null);setWriteError(null);setNotice(null);
    setTarget(null);setCode(null);setReason('');
    if(row) loadDetail(row.arn,0,[]); else {loader.current.clear();setDetailLoading(false);}
  }
  async function write(work,message) {
    if(writing||!detail) return;
    const arn = detail.arn;
    setWriting(true);onPending(true);setWriteError(null);setNotice(null);
    try {
      await work(arn);
      if(loader.current.current()===arn) {setNotice(message);setTarget(null);setCode(null);setReason('');}
    } catch(e) {
      if(loader.current.current()===arn) setWriteError(e.message);
    } finally {
      setWriting(false);onPending(false);
    }
    recs.reload();
    if(loader.current.current()===arn) loadDetail(arn,detail.index,detail.tokens);
  }
  function applyLifecycle() {
    const from = detail.recommendation.lifecycleStage;
    const built = lifecycleInput(from,target?.value,code?.value,reason);
    if(built.error) {setWriteError(t('Check the '+built.error+' value.',built.error+' の値を確認してください。'));return;}
    write(arn=>call('PUT',recommendationPath(arn,'/lifecycle'),built.input),t('Lifecycle stage updated.','ライフサイクルを更新しました。'));
  }
  function exclude(row,excluded) {
    write(async ()=>{
      const failure = exclusionFailure(await call('PUT','/v1/batch-update-recommendation-resource-exclusion',exclusionInput(row.arn,excluded)));
      if(failure) throw Error(failure);
    },excluded?t('Resource excluded.','リソースを除外しました。'):t('Resource included.','リソースを含めました。'));
  }
  const pager = (p,onPage)=><SpaceBetween direction="horizontal" size="xs">
    <Button disabled={p.loading||p.index===0} onClick={()=>onPage(p.index-1)}>{t('Previous','前へ')}</Button>
    <Button disabled={p.loading||!hasNext(p.tokens,p.index)} onClick={()=>onPage(p.index+1)}>{t('Next','次へ')}</Button></SpaceBetween>;
  const rec = detail?.recommendation;
  const targets = lifecycleTargets(rec).map(value=>({value,label:value}));
  return <Container header={<Header variant="h2" description={t('Recommendations marked Evaluated are two published checks this simulator applies to its own security groups and buckets. The others are operator-supplied synthetic data. Neither are AWS findings. Lifecycle stages and exclusions are stored by the simulator.','「シミュレーターの評価」の推奨事項は、公開されている 2 つのチェックを、このシミュレーターが自分のセキュリティグループとバケットに適用した結果です。ほかはオペレーターが用意した合成データです。どちらも AWS の検出結果ではありません。ライフサイクルと除外はシミュレーターが保存します。')}>{t('Trusted Advisor','Trusted Advisor')}</Header>}>
    <SpaceBetween size="l">
      {recs.error&&<Alert type="error" header={t('Recommendations could not be listed','推奨事項を一覧できませんでした')}>{recs.error}</Alert>}
      <SelectableTable label={t('Recommendations','推奨事項')} rowName={r => r.name + ' ' + r.id}
        loading={recs.loading} loadingText={t('Loading recommendations','推奨事項を読み込み中')} items={recs.rows} trackBy="arn"
        selectedItems={selected?recs.rows.filter(r=>r.arn===selected.arn):[]} onSelectionChange={({detail:d})=>select(d.selectedItems[0]||null)}
        empty={t('No recommendations.','推奨事項はありません。')}
        header={<Header counter={'('+recs.rows.length+')'} actions={pager(recs,page=>recs.load(page,recs.tokens))}>{t('Recommendations','推奨事項')}</Header>}
        columnDefinitions={[
          {id:'name',header:t('Name','名前'),minWidth:200,cell:r=>r.name},
          {id:'status',header:t('Status','ステータス'),minWidth:110,cell:r=><StatusIndicator type={statusType(r.status)}>{r.status}</StatusIndicator>},
          {id:'origin',header:t('Origin','出どころ'),minWidth:130,cell:r=>r.evaluated?t('Evaluated','シミュレーターの評価'):t('Operator data','オペレーターのデータ')},
          {id:'type',header:t('Type','種類'),minWidth:100,cell:r=>r.type},
          {id:'stage',header:t('Lifecycle','ライフサイクル'),minWidth:150,cell:r=>r.stage||'-'},
          {id:'counts',header:t('Error / warning / ok','エラー / 警告 / OK'),minWidth:160,cell:r=>r.counts},
          {id:'pillars',header:t('Pillars','柱'),minWidth:160,cell:r=>r.pillars},
          {id:'updated',header:t('Last updated','最終更新'),minWidth:210,cell:r=>r.updated}
        ]}/>
      {selected&&<Container header={<Header variant="h3">{selected.name}</Header>}>
        <SpaceBetween size="m">
          {detailError&&<Alert type="error" header={t('The recommendation could not be loaded','推奨事項を読み込めませんでした')}>{detailError}</Alert>}
          {writeError&&<Alert type="error" dismissible onDismiss={()=>setWriteError(null)}>{writeError}</Alert>}
          {notice&&<Alert type="success" dismissible onDismiss={()=>setNotice(null)}>{notice}</Alert>}
          {detailLoading&&!rec&&<StatusIndicator type="loading">{t('Loading','読み込み中')}</StatusIndicator>}
          {rec&&<ColumnLayout columns={3} variant="text-grid">
            <div><Box variant="awsui-key-label">{t('Description','説明')}</Box><div>{rec.description}</div></div>
            <div><Box variant="awsui-key-label">{t('Status','ステータス')}</Box><StatusIndicator type={statusType(rec.status)}>{rec.status}</StatusIndicator></div>
            <div><Box variant="awsui-key-label">{t('Lifecycle','ライフサイクル')}</Box><div>{rec.lifecycleStage||t('Not a prioritized recommendation','優先推奨事項ではありません')}</div></div>
            {rec.updateReason&&<div><Box variant="awsui-key-label">{t('Reason','理由')}</Box><div>{rec.updateReasonCode?rec.updateReasonCode+': ':''}{rec.updateReason}</div></div>}
            {rec.resolvedAt&&<div><Box variant="awsui-key-label">{t('Resolved at','解決日時')}</Box><div>{rec.resolvedAt}</div></div>}
            {rec.pillarSpecificAggregates?.costOptimizing&&<div><Box variant="awsui-key-label">{t('Estimated monthly savings','推定月間削減額')}</Box>
              <div>{rec.pillarSpecificAggregates.costOptimizing.estimatedMonthlySavings} ({rec.pillarSpecificAggregates.costOptimizing.estimatedPercentMonthlySavings}%)</div></div>}
          </ColumnLayout>}
          {rec&&targets.length>0&&<SpaceBetween direction="horizontal" size="s">
            <FormField label={t('New stage','新しいステージ')}><Select selectedOption={target} options={targets} disabled={writing} placeholder={t('Choose','選択')}
              onChange={({detail:d})=>setTarget(d.selectedOption)}/></FormField>
            <FormField label={t('Reason code','理由コード')}><Select selectedOption={code} options={REASON_CODES.map(value=>({value,label:value}))} disabled={writing}
              placeholder={t('Optional unless dismissing','却下時以外は任意')} onChange={({detail:d})=>setCode(d.selectedOption)}/></FormField>
            <FormField label={t('Reason','理由')} constraintText={t('10 to 4,096 characters; needed for other and to reopen','10〜4,096 文字。other と再オープン時は必須')}>
              <Input value={reason} disabled={writing} onChange={({detail:d})=>setReason(d.value)}/></FormField>
            <FormField label="&nbsp;"><Button variant="primary" disabled={writing||detailLoading||!target} onClick={applyLifecycle}>{t('Update lifecycle','ライフサイクルを更新')}</Button></FormField>
          </SpaceBetween>}
          {rec&&<Table items={detail.resources} trackBy="arn" loading={detailLoading} loadingText={t('Loading resources','リソースを読み込み中')}
            empty={t('No resources.','リソースはありません。')}
            header={<Header counter={'('+detail.resources.length+')'} actions={pager({loading:detailLoading||writing,index:detail.index,tokens:detail.tokens},page=>loadDetail(detail.arn,page,detail.tokens))}>{t('Resources','リソース')}</Header>}
            columnDefinitions={[
              {id:'resource',header:t('Resource','リソース'),minWidth:180,cell:r=>r.resource},
              {id:'details',header:t('Details','詳細'),minWidth:220,cell:r=>r.details||'-'},
              {id:'region',header:t('Region','リージョン'),minWidth:120,cell:r=>r.region},
              {id:'status',header:t('Status','ステータス'),minWidth:110,cell:r=><StatusIndicator type={statusType(r.status)}>{r.status}</StatusIndicator>},
              {id:'excluded',header:t('Exclusion','除外'),minWidth:110,cell:r=>r.excluded?t('Excluded','除外'):t('Included','含める')},
              {id:'updated',header:t('Last updated','最終更新'),minWidth:210,cell:r=>r.updated},
              {id:'actions',header:t('Actions','操作'),minWidth:120,cell:r=>rec.type==='standard'?
                <Button disabled={writing||detailLoading} onClick={()=>exclude(r,!r.excluded)}>{r.excluded?t('Include','含める'):t('Exclude','除外')}</Button>:'-'}
            ]}/>}
        </SpaceBetween>
      </Container>}
      {checks.error&&<Alert type="error" header={t('Checks could not be listed','チェックを一覧できませんでした')}>{checks.error}</Alert>}
      <Table loading={checks.loading} loadingText={t('Loading checks','チェックを読み込み中')} items={checks.rows} trackBy="arn"
        empty={t('No checks.','チェックはありません。')}
        header={<Header counter={'('+checks.rows.length+')'} actions={pager(checks,page=>checks.load(page,checks.tokens))}>{t('Checks','チェック')}</Header>}
        columnDefinitions={[
          {id:'name',header:t('Name','名前'),minWidth:200,cell:c=>c.name},
          {id:'id',header:t('Check ID','チェック ID'),minWidth:160,cell:c=>c.id},
          {id:'source',header:t('Source','ソース'),minWidth:120,cell:c=>c.source},
          {id:'pillars',header:t('Pillars','柱'),minWidth:160,cell:c=>c.pillars},
          {id:'services',header:t('Services','サービス'),minWidth:140,cell:c=>c.services},
          {id:'provenance',header:t('Provenance','来歴'),minWidth:260,cell:c=>c.provenance}
        ]}/>
    </SpaceBetween>
  </Container>;
}
